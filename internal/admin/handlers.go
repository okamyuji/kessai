package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/a-h/templ"
	"github.com/jackc/pgx/v5"

	"github.com/okamyuji/kessai/internal/httpx/httpxproto"
	"github.com/okamyuji/kessai/internal/ledger"
	"github.com/okamyuji/kessai/internal/payment"
	"github.com/okamyuji/kessai/internal/payment/statemachine"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/problem"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
	"github.com/okamyuji/kessai/web/templates"
)

// SessionCookieName セッションIDを載せるCookie名
const SessionCookieName = "kessai_admin_sid"

// Deps 管理画面ハンドラの依存
type Deps struct {
	Logger       *slog.Logger
	Queries      *sqlc.Queries
	Sessions     SessionStore
	IDs          idgen.Generator
	Stripe       stripeclient.Client
	UseCase      *payment.UseCase
	Store        payment.Store
	LoginLimiter *RateLimiter // アカウント単位
	IPLimiter    *RateLimiter // IP単位
	SessionTTL   time.Duration
	// Breaker 管理画面のヘッダに出すStripe呼び出しのブレーカー状態
	Breaker interface{ State() breaker.State }
}

// -- ミドルウェア -------------------------------------------------------------

type ctxKeyAdminID struct{}

// UserIDFromContext 現在のadmin_user_idを取り出します
func UserIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyAdminID{}).(string)
	return v
}

// redirectToLogin htmxの要求はXHRが303を追ってログイン画面を取り込むだけで画面が変わらないので、HX-Redirectでページごと移す。
// 履歴の復元はHX-Redirectを読まず2xxと3xxだけを差し替えるので、303のままログイン画面を返す。
func redirectToLogin(w http.ResponseWriter, r *http.Request) {
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", "/admin/login")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

// RequireAuth セッションを検証し、未認証は /admin/login にリダイレクトします
func (d *Deps) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ログアウト後の「戻る」で、ブラウザのキャッシュから決済の画面を出さない
		w.Header().Set("Cache-Control", "no-store")
		c, err := r.Cookie(SessionCookieName)
		if err != nil {
			redirectToLogin(w, r)
			return
		}
		uid, err := d.Sessions.LookupSession(r.Context(), c.Value)
		if err != nil {
			redirectToLogin(w, r)
			return
		}
		ctx := context.WithValue(r.Context(), ctxKeyAdminID{}, uid)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// -- ハンドラ -----------------------------------------------------------------

// LoginForm GET /admin/login
func (d *Deps) LoginForm(w http.ResponseWriter, r *http.Request) {
	d.render(w, r, templates.LoginPage(csrfToken(r)))
}

// csrfToken フォームに埋め込むCSRFトークンを返します。
// httpxミドルウェアがhttpxprotoの共有キーで埋めるContext上の値を優先する。
// 初回アクセスはCookieがまだリクエストに無いため、Context経由が唯一の受け渡し経路になる。
func csrfToken(r *http.Request) string {
	if token := httpxproto.CSRFTokenFromContext(r.Context()); token != "" {
		return token
	}
	// ミドルウェアを通らずに呼ばれた場合のフォールバック
	if c, err := r.Cookie(httpxproto.CSRFCookieName); err == nil {
		return c.Value
	}
	return ""
}

// render templのコンポーネントをHTMLとして書き出します。
func (d *Deps) render(w http.ResponseWriter, r *http.Request, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := c.Render(r.Context(), w); err != nil {
		d.Logger.Error("admin render", "err", err)
	}
}

// Login POST /admin/login: 認証成功でCookie発行→/admin/へリダイレクト
func (d *Deps) Login(w http.ResponseWriter, r *http.Request) {
	email, pwd, p := parseLoginForm(r)
	if p != nil {
		p.Write(w, d.Logger)
		return
	}
	if p := d.applyLoginRateLimit(w, r, email); p != nil {
		p.Write(w, d.Logger)
		return
	}
	user, p := d.lookupAdminUser(r.Context(), email, pwd)
	if p != nil {
		p.Write(w, d.Logger)
		return
	}
	sid, err := d.Sessions.CreateSession(r.Context(), user.ID, d.SessionTTL)
	if err != nil {
		problem.Internal("session発行失敗").Write(w, d.Logger)
		return
	}
	d.setSessionCookie(w, sid)
	_ = d.Queries.InsertAuditLog(r.Context(), sqlc.InsertAuditLogParams{
		ID: d.IDs.New(), Actor: user.ID, Action: "login",
		SubjectType: "admin_user", SubjectID: user.ID, Detail: []byte(`{}`),
	})
	http.Redirect(w, r, "/admin/", http.StatusSeeOther)
}

func parseLoginForm(r *http.Request) (string, string, *problem.Problem) {
	if err := r.ParseForm(); err != nil {
		return "", "", problem.Validation("フォーム解析失敗")
	}
	email := r.PostForm.Get("email")
	pwd := r.PostForm.Get("password")
	if email == "" || pwd == "" {
		return "", "", problem.Validation("email/password必須")
	}
	return email, pwd, nil
}

func (d *Deps) applyLoginRateLimit(_ http.ResponseWriter, r *http.Request, email string) *problem.Problem {
	if !d.IPLimiter.Allow(httpxproto.ClientIP(r)) || !d.LoginLimiter.Allow(email) {
		return problem.RateLimited("試行回数が上限を超えた。時間を置いて再試行する")
	}
	return nil
}

func (d *Deps) lookupAdminUser(ctx context.Context, email, pwd string) (sqlc.AdminUser, *problem.Problem) {
	user, err := d.Queries.GetAdminUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return sqlc.AdminUser{}, problem.Unauthorized("認証失敗")
		}
		return sqlc.AdminUser{}, problem.Internal("DBエラー")
	}
	ok, err := VerifyPassword(pwd, user.PasswordHash)
	if err != nil || !ok {
		return sqlc.AdminUser{}, problem.Unauthorized("認証失敗")
	}
	return user, nil
}

// Logout POST /admin/logout
func (d *Deps) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(SessionCookieName); err == nil {
		_ = d.Sessions.DestroySession(r.Context(), c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

// Dashboard GET /admin/
// htmxの要求（HX-Request: true）には表の部分だけを返します。
func (d *Deps) Dashboard(w http.ResponseWriter, r *http.Request) {
	f := ParsePaymentFilter(r.URL.Query())
	// 次ページの有無を知るため1件多く取る
	rows, err := d.Queries.ListPaymentsFiltered(r.Context(), sqlc.ListPaymentsFilteredParams{
		State: f.State, CreatedFrom: f.From, CreatedTo: f.To,
		Limit: pageSize + 1, Offset: (f.Page - 1) * pageSize,
	})
	if err != nil {
		problem.Internal("一覧取得失敗").Write(w, d.Logger)
		return
	}
	view := templates.PaymentFilterView{
		FromDate: f.FromDate, ToDate: f.ToDate, Page: int(f.Page), HasNext: len(rows) > pageSize,
	}
	if f.State != nil {
		view.State = string(*f.State)
	}
	rows = rows[:min(len(rows), pageSize)]
	if isHTMX(r) {
		d.render(w, r, templates.PaymentsTable(rows, view))
		return
	}
	d.render(w, r, templates.PaymentsPage(d.Breaker.State(), csrfToken(r), rows, view))
}

// pageSize 一覧の1ページの件数
const pageSize = 50

// isHTMX 部分HTMLを返す要求かを判定します。
// htmxが履歴を戻すときの取り直しはbody全体を差し替えるので、ページ全体を返す。
func isHTMX(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-History-Restore-Request") != "true"
}

// Refund POST /admin/payments/{payment_id}/refund
// フォーム: amount_jpy=N, refunded_jpy=<画面を開いた時点の返金累計>, reason=<任意>
func (d *Deps) Refund(w http.ResponseWriter, r *http.Request) {
	paymentID := r.PathValue("payment_id")
	if err := r.ParseForm(); err != nil {
		problem.Validation("フォーム解析失敗").Write(w, d.Logger)
		return
	}
	amountRaw := r.PostForm.Get("amount_jpy")
	amount64, err := strconv.ParseInt(amountRaw, 10, 64)
	if err != nil || amount64 <= 0 {
		problem.Validation("amount_jpyは正の整数").Write(w, d.Logger)
		return
	}
	shown, err := strconv.ParseInt(r.PostForm.Get("refunded_jpy"), 10, 64)
	if err != nil {
		problem.Validation("画面が古い可能性があります。画面を開き直してから操作し直してください").Write(w, d.Logger)
		return
	}
	// 応答を受け取れずに送り直した返金が、次の連番で二重に確定しないよう、画面を開いた時点の累計と比べる
	if err := d.checkRefundedUnchanged(r.Context(), paymentID, shown); err != nil {
		d.translateRefundError(w, err)
		return
	}
	amt, _ := money.New(amount64)
	reason := r.PostForm.Get("reason")
	adminID := UserIDFromContext(r.Context())
	res, err := d.ExecuteRefund(r.Context(), paymentID, amt, reason, adminID)
	if err != nil {
		d.translateRefundError(w, err)
		return
	}
	d.writeActionResult(w, r, res)
}

// Capture POST /admin/payments/{payment_id}/capture
// オーソリ済み取引の全額キャプチャ（FR-A2、部分キャプチャはスコープ外）
func (d *Deps) Capture(w http.ResponseWriter, r *http.Request) {
	paymentID := r.PathValue("payment_id")
	adminID := UserIDFromContext(r.Context())
	res, err := d.ExecuteCapture(r.Context(), paymentID, adminID)
	if err != nil {
		d.translateRefundError(w, err)
		return
	}
	d.writeActionResult(w, r, res)
}

// writeActionResult 返金とキャプチャの成功応答。htmxからの要求には、画面を読み直させる204を返します。
// それ以外の要求には、既存のJSON APIのとおり結果をJSONで返す。
func (d *Deps) writeActionResult(w http.ResponseWriter, r *http.Request, res any) {
	if isHTMX(r) {
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// CaptureResult キャプチャAPIの応答
type CaptureResult struct {
	PaymentID string `json:"payment_id"`
	State     string `json:"state"`
	StripeRef string `json:"stripe_payment_intent_id"`
}

// ErrNotCapturable authorized以外の状態へのキャプチャ要求
var ErrNotCapturable = errors.New("admin: authorized状態ではないためキャプチャ不可")

// capturablePayment キャプチャ可能な決済の取得と事前検証
func (d *Deps) capturablePayment(ctx context.Context, paymentID string) (sqlc.Payment, money.JPY, error) {
	pay, err := d.Queries.GetPayment(ctx, paymentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return pay, money.JPY{}, ErrPaymentNotFound
		}
		return pay, money.JPY{}, err
	}
	if pay.State != sqlc.PaymentStateAuthorized {
		return pay, money.JPY{}, ErrNotCapturable
	}
	if pay.StripePaymentIntentID == nil {
		return pay, money.JPY{}, errors.New("admin: PaymentIntent未設定")
	}
	amount, err := money.New(pay.AmountJpy)
	if err != nil {
		return pay, money.JPY{}, err
	}
	return pay, amount, nil
}

// ExecuteCapture 手動キャプチャの業務ロジック本体（FR-A2）。
// StripeへのCapture呼び出し成功後、状態遷移・台帳記帳・監査ログを同一トランザクションで反映する。
// 後からWebhookのpayment_intent.succeededが届いても、遷移テーブル違反は無視され、
// 台帳はWebhook経路と同じtransfer_id（{payment_id}:capture:1）のON CONFLICTで二重記帳しない。
func (d *Deps) ExecuteCapture(ctx context.Context, paymentID, adminID string) (*CaptureResult, error) {
	pay, amount, err := d.capturablePayment(ctx, paymentID)
	if err != nil {
		return nil, err
	}
	// Stripeへ送った後にブラウザが切れても、Stripeの応答を受けてDBへ記録し終えるまで続ける。
	// 待ち時間の上限はstripe-goに任せる（1回80秒のHTTPタイムアウトで、通信の失敗や5xxなどを既定で2回まで再試行する）
	ctx = context.WithoutCancel(ctx)
	intent, err := d.Stripe.CapturePaymentIntent(ctx, stripeclient.CaptureRequest{
		IdempotencyMaster: paymentID,
		PaymentIntentID:   *pay.StripePaymentIntentID,
		Amount:            amount,
	})
	if err != nil {
		return nil, err
	}
	tx, err := d.Store.StartTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qTx := tx.Queries()
	next, err := d.UseCase.ApplyEvent(ctx, tx, paymentID, adminID, statemachine.EventCapture)
	if err != nil {
		return nil, err
	}
	transfer, err := ledger.BuildCaptureTransfer(paymentID, 1, amount)
	if err != nil {
		return nil, err
	}
	if _, err := d.writeTransfer(ctx, qTx, transfer); err != nil {
		return nil, err
	}
	detail, _ := json.Marshal(map[string]any{
		"amount_jpy": amount.Int64(), "stripe_payment_intent_id": intent.ID,
	})
	if err := qTx.InsertAuditLog(ctx, sqlc.InsertAuditLogParams{
		ID: d.IDs.New(), Actor: adminID, Action: "capture",
		SubjectType: "payment", SubjectID: paymentID, Detail: detail,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &CaptureResult{PaymentID: paymentID, State: string(next), StripeRef: intent.ID}, nil
}

// RefundResult 返金APIの応答
type RefundResult struct {
	PaymentID   string `json:"payment_id"`
	State       string `json:"state"`
	RefundedJPY int64  `json:"refunded_jpy"`
	StripeRef   string `json:"stripe_refund_id"`
}

// ErrExceedsAmount 返金累計が取引金額を超過
var ErrExceedsAmount = errors.New("admin: refund超過")

// ErrRefundedChanged 画面を開いた後に返金累計が変わった
var ErrRefundedChanged = errors.New("admin: 画面表示後に返金累計が変わった")

func (d *Deps) checkRefundedUnchanged(ctx context.Context, paymentID string, shown int64) error {
	pay, err := d.Queries.GetPayment(ctx, paymentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPaymentNotFound
	}
	if err != nil {
		return err
	}
	if pay.RefundedJpy != shown {
		return ErrRefundedChanged
	}
	return nil
}

// ErrPaymentNotFound 決済見つからず
var ErrPaymentNotFound = errors.New("admin: payment not found")

// ExecuteRefund 業務ロジック本体。テストからも直接呼べる。
// 手順: (1) 取引取得と超過検証、(2) StripeへRefund、(3) 遷移テーブル駆動でstate更新+履歴+
// refunded_jpy加算+ledger記帳、を同一トランザクションで反映。
func (d *Deps) ExecuteRefund(ctx context.Context, paymentID string, amount money.JPY, reason, adminID string) (*RefundResult, error) {
	pay, err := d.Queries.GetPayment(ctx, paymentID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPaymentNotFound
		}
		return nil, err
	}
	if amount.Int64() > pay.AmountJpy-pay.RefundedJpy {
		return nil, ErrExceedsAmount
	}
	if pay.StripePaymentIntentID == nil {
		return nil, errors.New("admin: PaymentIntent未設定")
	}
	refundSeq, err := d.nextRefundSeq(ctx, paymentID)
	if err != nil {
		return nil, err
	}
	// Stripeへ送った後にブラウザが切れても、Stripeの応答を受けてDBへ記録し終えるまで続ける。
	// 待ち時間の上限はstripe-goに任せる（1回80秒のHTTPタイムアウトで、通信の失敗や5xxなどを既定で2回まで再試行する）
	ctx = context.WithoutCancel(ctx)
	rf, err := d.Stripe.Refund(ctx, stripeclient.RefundRequest{
		IdempotencyMaster: paymentID,
		PaymentIntentID:   *pay.StripePaymentIntentID,
		Amount:            amount,
		RefundSeq:         refundSeq,
		Reason:            reason,
	})
	if err != nil {
		return nil, err
	}
	return d.applyRefundTx(ctx, paymentID, adminID, reason, amount, refundSeq, rf.ID)
}

// applyRefundTx 返金のDB反映。refunded_jpy加算・状態遷移・台帳記帳・監査ログを同一トランザクションで行う
func (d *Deps) applyRefundTx(ctx context.Context, paymentID, adminID, reason string, amount money.JPY, refundSeq int, stripeRefundID string) (*RefundResult, error) {
	tx, err := d.Store.StartTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qTx := tx.Queries()
	// 台帳を先に書く。同じ連番の返金が重なってStripeが同じ返金を返したとき、
	// 後のトランザクションは一意制約で0行になるので、加算と監査ログを飛ばす
	transfer, err := ledger.BuildRefundTransfer(paymentID, refundSeq, amount)
	if err != nil {
		return nil, err
	}
	inserted, err := d.writeTransfer(ctx, qTx, transfer)
	if err != nil {
		return nil, err
	}
	if !inserted {
		_ = tx.Rollback(ctx)
		pay, err := d.Queries.GetPayment(ctx, paymentID)
		if err != nil {
			return nil, err
		}
		return &RefundResult{PaymentID: paymentID, State: string(pay.State), RefundedJPY: pay.RefundedJpy, StripeRef: stripeRefundID}, nil
	}
	// 返金累計を更新
	upd, err := qTx.AddRefundedAmount(ctx, sqlc.AddRefundedAmountParams{ID: paymentID, RefundedJpy: amount.Int64()})
	if err != nil {
		return nil, err
	}
	// 状態遷移: 累計=全額 → RefundFull、それ以外 → RefundPartial
	event := statemachine.EventRefundPartial
	if upd.RefundedJpy == upd.AmountJpy {
		event = statemachine.EventRefundFull
	}
	next, err := d.UseCase.ApplyEvent(ctx, tx, paymentID, adminID, event)
	if err != nil {
		return nil, err
	}
	// 監査ログ
	detail, _ := json.Marshal(map[string]any{
		"amount_jpy": amount.Int64(), "reason": reason, "stripe_refund_id": stripeRefundID,
	})
	if err := qTx.InsertAuditLog(ctx, sqlc.InsertAuditLogParams{
		ID: d.IDs.New(), Actor: adminID, Action: "refund",
		SubjectType: "payment", SubjectID: paymentID, Detail: detail,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &RefundResult{
		PaymentID: paymentID, State: string(next),
		RefundedJPY: upd.RefundedJpy, StripeRef: stripeRefundID,
	}, nil
}

// nextRefundSeq 返金連番を台帳の返金行数から決定的に導出する。Stripe成功後にDB反映が失敗しても、
// 再実行時は台帳が未記帳のまま同じ連番を導出し、同一派生キーの再送になるため二重返金しない。
// 並行して同一決済へ返金した場合は同一派生キー・異なる金額となりStripe側がidempotency_errorで拒否する。
func (d *Deps) nextRefundSeq(ctx context.Context, paymentID string) (int, error) {
	entries, err := d.Queries.ListLedgerByPayment(ctx, paymentID)
	if err != nil {
		return 0, err
	}
	seq := 1
	for _, e := range entries {
		if e.Account == sqlc.LedgerAccountRefunds && e.Side == sqlc.LedgerSideDebit {
			seq++
		}
	}
	return seq, nil
}

// writeTransfer 借方と貸方を書きます。戻り値は、同じtransfer_idがまだ無く借方を書けたときにtrueです。
func (d *Deps) writeTransfer(ctx context.Context, qTx *sqlc.Queries, transfer ledger.Transfer) (bool, error) {
	n, err := d.insertEntry(ctx, qTx, transfer.Debit)
	if err != nil {
		return false, err
	}
	if _, err := d.insertEntry(ctx, qTx, transfer.Credit); err != nil {
		return false, err
	}
	return n == 1, nil
}

func (d *Deps) insertEntry(ctx context.Context, qTx *sqlc.Queries, le ledger.Entry) (int64, error) {
	return qTx.InsertLedgerEntry(ctx, sqlc.InsertLedgerEntryParams{
		ID:         d.IDs.New(),
		TransferID: le.TransferID,
		Account:    sqlc.LedgerAccount(le.Account),
		Side:       sqlc.LedgerSide(le.Side),
		AmountJpy:  le.Amount.Int64(),
		PaymentID:  le.PaymentID,
	})
}

// pspUnavailableDetail エラー文の内部の前置きを画面へ出さないため、固定の文を返す
const pspUnavailableDetail = "決済代行が一時的に利用できない。時間を置いて再試行する"

func (d *Deps) translateRefundError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrPaymentNotFound):
		problem.Validation("決済が見つからない").Write(w, d.Logger)
	case errors.Is(err, ErrExceedsAmount):
		problem.RefundExceedsAmount("返金額が残額を超える").Write(w, d.Logger)
	case errors.Is(err, ErrRefundedChanged):
		problem.InvalidTransition("画面を開いた後に返金累計が変わりました。画面を開き直してから操作し直してください").Write(w, d.Logger)
	case errors.Is(err, ErrNotCapturable):
		problem.InvalidTransition("この状態の決済はキャプチャできない").Write(w, d.Logger)
	case errors.Is(err, statemachine.ErrInvalidTransition):
		problem.InvalidTransition("現在の状態ではこの操作はできない").Write(w, d.Logger)
	case errors.Is(err, stripeclient.ErrPSPUnavailable):
		problem.PSPUnavailable(pspUnavailableDetail).Write(w, d.Logger)
	default:
		d.Logger.Error("refund失敗", "err", err)
		problem.Internal("内部エラー").Write(w, d.Logger)
	}
}

func (d *Deps) setSessionCookie(w http.ResponseWriter, sid string) {
	c := &http.Cookie{
		Name:     SessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().Add(d.SessionTTL),
	}
	http.SetCookie(w, c)
}
