package admin_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/payment"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
	"github.com/okamyuji/kessai/internal/testsupport/pgcontainer"
)

var sharedPG *pgcontainer.Container

// newPOST フォームPOSTリクエストヘルパ
func newPOST(t *testing.T, target, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequest("POST", target, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

// recordAndCall ResponseRecorderでハンドラを呼ぶ
func recordAndCall(h http.HandlerFunc, r *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h(rr, r)
	return rr
}

func TestMain(m *testing.M) {
	if os.Getenv("KESSAI_SKIP_INTEGRATION") != "" {
		os.Exit(m.Run())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c, err := pgcontainer.Start(ctx)
	if err != nil {
		log.Printf("pgcontainer未起動: %v", err)
		os.Exit(m.Run())
	}
	sharedPG = c
	code := m.Run()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopCancel()
	_ = sharedPG.Stop(stopCtx)
	os.Exit(code)
}

func requirePG(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if sharedPG == nil {
		t.Skip("testcontainers未起動")
	}
	if err := sharedPG.Reset(context.Background()); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	return sharedPG.Pool()
}

// stubStripeRefund 返金だけスタブする
type stubStripeRefund struct {
	mu       sync.Mutex
	err      error
	seqs     []int
	captures []stripeclient.CaptureRequest
	// createStatus 作成した返金のstatus。空ならsucceeded
	createStatus string
	// emptyStatus 作成した返金のstatusを空で返す（Stripeの文書ではstatusはnullになりうる）
	emptyStatus bool
	// errAfterCreate Stripeが返金を作った後に応答が失われたことを再現する
	errAfterCreate error
	// created Stripe側に作られた返金。ListRefundsが返す
	created []stripeclient.Refund
	// listErr ListRefundsのエラー
	listErr   error
	listCalls int
	// onList ListRefundsの最初に呼ぶ（照合の間に別の試行が作られたことの再現用）
	onList func()
	// afterSuccess Stripe成功を返す直前に呼ぶ（ブラウザ切断の再現用）
	afterSuccess func()
	// onGet 返金を取り直す直前に呼ぶ
	onGet func()
	// during Stripeの呼び出し中に呼ぶ。そのあと渡されたctxが取り消されていれば、stripe-goと同じくctxのエラーを返す
	during func()
}

func (s *stubStripeRefund) inFlight(ctx context.Context) error {
	if s.during != nil {
		s.during()
	}
	return ctx.Err()
}

func (s *stubStripeRefund) succeeded() {
	if s.afterSuccess != nil {
		s.afterSuccess()
	}
}

func (*stubStripeRefund) CreatePaymentIntent(context.Context, stripeclient.CreateIntentRequest) (*stripeclient.Intent, error) {
	return &stripeclient.Intent{ID: "pi_test", ClientSecret: "cs_test", Status: "requires_confirmation"}, nil
}
func (*stubStripeRefund) RetrievePaymentIntent(context.Context, string) (*stripeclient.Intent, error) {
	return nil, nil
}
func (s *stubStripeRefund) CapturePaymentIntent(ctx context.Context, req stripeclient.CaptureRequest) (*stripeclient.Intent, error) {
	s.captures = append(s.captures, req)
	if s.err != nil {
		return nil, s.err
	}
	if err := s.inFlight(ctx); err != nil {
		return nil, err
	}
	s.succeeded()
	return &stripeclient.Intent{ID: req.PaymentIntentID, Status: "succeeded", AmountJPY: req.Amount.Int64()}, nil
}
func (s *stubStripeRefund) Refund(ctx context.Context, req stripeclient.RefundRequest) (*stripeclient.Refund, error) {
	s.mu.Lock()
	s.seqs = append(s.seqs, req.RefundSeq)
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if err := s.inFlight(ctx); err != nil {
		return nil, err
	}
	status := s.createStatus
	if status == "" {
		status = "succeeded"
	}
	if s.emptyStatus {
		status = ""
	}
	rf := stripeclient.Refund{
		ID: fmt.Sprintf("re_%s_%d", req.IdempotencyMaster, req.RefundSeq), Status: status,
		AmountJPY: req.Amount.Int64(), PaymentIntentID: req.PaymentIntentID, AttemptID: req.AttemptID,
	}
	s.mu.Lock()
	s.created = append(s.created, rf)
	s.mu.Unlock()
	s.succeeded()
	if s.errAfterCreate != nil {
		return nil, s.errAfterCreate
	}
	return &rf, nil
}

func (s *stubStripeRefund) ListRefunds(context.Context, string) ([]stripeclient.Refund, error) {
	if s.onList != nil {
		s.onList()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls++
	if s.listErr != nil {
		return nil, s.listErr
	}
	return append([]stripeclient.Refund(nil), s.created...), nil
}

func (s *stubStripeRefund) GetRefund(_ context.Context, id string) (*stripeclient.Refund, error) {
	if s.onGet != nil {
		s.onGet()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rf := range s.created {
		if rf.ID == id {
			return &rf, nil
		}
	}
	return nil, fmt.Errorf("返金 %s がない", id)
}

// setStatus Stripe側で返金のstatusが変わったことを再現する
func (s *stubStripeRefund) setStatus(id, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.created {
		if s.created[i].ID == id {
			s.created[i].Status = status
		}
	}
}

// sentSeqs Stripeへ送った返金の連番
func (s *stubStripeRefund) sentSeqs() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.seqs...)
}

func setupCapturedPayment(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (paymentID string, deps *admin.Deps, uc *payment.UseCase, stripe *stubStripeRefund) {
	t.Helper()
	return setupPaymentInState(t, ctx, pool, "captured")
}

// setupPaymentInState 指定状態のpayments行と依存一式をシードする
func setupPaymentInState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, state string) (paymentID string, deps *admin.Deps, uc *payment.UseCase, stripe *stubStripeRefund) {
	t.Helper()
	q := sqlc.New(pool)
	// 商品と payments(amount=1000, stripe_payment_intent_id=pi_x) をシード
	ids := idgen.NewDefault()
	prodID := ids.New()
	paymentID = ids.New()
	pi := "pi_test"
	if _, err := pool.Exec(ctx,
		`INSERT INTO products (id, name, price_jpy, tokusho_snapshot) VALUES ($1,$2,$3,$4::jsonb)`,
		prodID, "デモ", int64(1000), `{}`); err != nil {
		t.Fatalf("seed product: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO payments (id, product_id, amount_jpy, state, stripe_payment_intent_id) VALUES ($1,$2,$3,$4::payment_state,$5)`,
		paymentID, prodID, int64(1000), state, pi); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	stripe = &stubStripeRefund{}
	store := payment.NewPGStore(pool, q)
	uc = payment.NewUseCase(store, stripe, idgen.NewDefault(), "manual", time.Hour)
	deps = &admin.Deps{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries:      q,
		Sessions:     admin.NewPGSessionStore(q, idgen.NewDefault()),
		IDs:          idgen.NewDefault(),
		Stripe:       stripe,
		UseCase:      uc,
		Store:        store,
		LoginLimiter: admin.NewRateLimiter(time.Minute, 5),
		IPLimiter:    admin.NewRateLimiter(time.Minute, 20),
		SessionTTL:   time.Hour,
		Breaker:      fixedBreaker{state: breaker.StateClosed},
	}
	return paymentID, deps, uc, stripe
}

func TestExecuteRefund_PartialThenFull(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)

	// 半額返金 → partially_refunded
	res1, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(400), "顧客要望", "admin-1")
	if err != nil {
		t.Fatalf("refund1: %v", err)
	}
	if res1.State != "partially_refunded" || res1.RefundedJPY != 400 {
		t.Fatalf("res1=%+v", res1)
	}
	// 残額全部 → refunded
	res2, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(600), "全額返金", "admin-1")
	if err != nil {
		t.Fatalf("refund2: %v", err)
	}
	if res2.State != "refunded" || res2.RefundedJPY != 1000 {
		t.Fatalf("res2=%+v", res2)
	}
	// 監査ログが2件（refund action）
	q := sqlc.New(pool)
	logs, err := q.ListAuditLogs(ctx, 10)
	if err != nil {
		t.Fatalf("audit list: %v", err)
	}
	refundCount := 0
	for _, l := range logs {
		if l.Action == "refund" {
			refundCount++
		}
	}
	if refundCount != 2 {
		t.Fatalf("audit refund count=%d want 2", refundCount)
	}
}

// TestExecuteRefund_WritesLedgerEntries 返金が借方refunds・貸方psp_receivableの2行を台帳へ追記することを検証する
func TestExecuteRefund_WritesLedgerEntries(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)

	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(400), "顧客要望", "admin-1"); err != nil {
		t.Fatalf("refund: %v", err)
	}
	entries, err := sqlc.New(pool).ListLedgerByPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("ledger list: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("ledger entries=%d want 2", len(entries))
	}
	wantTID := paymentID + ":refund:1"
	var debitOK, creditOK bool
	for _, e := range entries {
		if e.TransferID != wantTID {
			t.Fatalf("transfer_id=%s want %s", e.TransferID, wantTID)
		}
		if e.AmountJpy != 400 {
			t.Fatalf("amount=%d want 400", e.AmountJpy)
		}
		switch {
		case e.Side == "debit" && e.Account == "refunds":
			debitOK = true
		case e.Side == "credit" && e.Account == "psp_receivable":
			creditOK = true
		}
	}
	if !debitOK || !creditOK {
		t.Fatalf("借方refunds/貸方psp_receivableの組になっていない: %+v", entries)
	}
}

// TestExecuteRefund_RefundSeqDeterministic 返金連番が1,2と決定的に増加しStripeの派生キーへ渡ることを検証する
func TestExecuteRefund_RefundSeqDeterministic(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupCapturedPayment(t, ctx, pool)

	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(400), "1回目", "admin-1"); err != nil {
		t.Fatalf("refund1: %v", err)
	}
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(600), "2回目", "admin-1"); err != nil {
		t.Fatalf("refund2: %v", err)
	}
	if len(stripe.seqs) != 2 || stripe.seqs[0] != 1 || stripe.seqs[1] != 2 {
		t.Fatalf("seqs=%v want [1 2]", stripe.seqs)
	}
	entries, err := sqlc.New(pool).ListLedgerByPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("ledger list: %v", err)
	}
	tids := map[string]bool{}
	for _, e := range entries {
		tids[e.TransferID] = true
	}
	if !tids[paymentID+":refund:1"] || !tids[paymentID+":refund:2"] {
		t.Fatalf("決定的なtransfer_idになっていない: %v", tids)
	}
}

// TestExecuteCapture_AuthorizedToCaptured 手動キャプチャでcapturedへ遷移し台帳・監査ログが記録されることを検証する
func TestExecuteCapture_AuthorizedToCaptured(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupPaymentInState(t, ctx, pool, "authorized")

	res, err := deps.ExecuteCapture(ctx, paymentID, "admin-1")
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if res.State != "captured" {
		t.Fatalf("state=%s want captured", res.State)
	}
	if len(stripe.captures) != 1 || stripe.captures[0].PaymentIntentID != "pi_test" || stripe.captures[0].Amount.Int64() != 1000 {
		t.Fatalf("Stripeキャプチャ呼び出しが不正: %+v", stripe.captures)
	}
	q := sqlc.New(pool)
	entries, err := q.ListLedgerByPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	// Webhook経路(outboxhandler)と同じtransfer_id導出であること（二重記帳防止の根拠）
	wantTID := paymentID + ":capture:1"
	if len(entries) != 2 || entries[0].TransferID != wantTID || entries[1].TransferID != wantTID {
		t.Fatalf("台帳が2行・transfer_id=%sでない: %+v", wantTID, entries)
	}
	logs, err := q.ListAuditLogs(ctx, 10)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	found := false
	for _, l := range logs {
		if l.Action == "capture" && l.SubjectID == paymentID {
			found = true
		}
	}
	if !found {
		t.Fatalf("監査ログにcaptureが無い: %+v", logs)
	}
}

// TestExecuteCapture_InvalidState authorized以外の状態ではキャプチャできないことを検証する
func TestExecuteCapture_InvalidState(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupCapturedPayment(t, ctx, pool)

	if _, err := deps.ExecuteCapture(ctx, paymentID, "admin-1"); !errors.Is(err, admin.ErrNotCapturable) {
		t.Fatalf("err=%v want ErrNotCapturable", err)
	}
	if len(stripe.captures) != 0 {
		t.Fatalf("不正状態でStripeを呼んでいる")
	}
}

// TestExecuteCapture_StripeError StripeキャプチャAPIが失敗したらエラーを返しDBを変更しないことを検証する
func TestExecuteCapture_StripeError(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupPaymentInState(t, ctx, pool, "authorized")
	stripe.err = errors.New("stripe down")

	if _, err := deps.ExecuteCapture(ctx, paymentID, "admin-1"); err == nil {
		t.Fatalf("エラーが返らない")
	}
	q := sqlc.New(pool)
	pay, err := q.GetPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("get payment: %v", err)
	}
	if string(pay.State) != "authorized" {
		t.Fatalf("失敗時に状態が変わっている: %s", pay.State)
	}
	entries, err := q.ListLedgerByPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("失敗時に台帳へ記帳されている: %d件", len(entries))
	}
}

// TestExecuteCapture_PaymentNotFound 存在しない決済へのキャプチャはErrPaymentNotFoundになることを検証する
func TestExecuteCapture_PaymentNotFound(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	_, deps, _, _ := setupPaymentInState(t, ctx, pool, "authorized")
	if _, err := deps.ExecuteCapture(ctx, "nonexistent-id", "admin-1"); !errors.Is(err, admin.ErrPaymentNotFound) {
		t.Fatalf("err=%v want ErrPaymentNotFound", err)
	}
}

// TestExecuteRefund_StripeError Stripe返金APIが失敗したらエラーを返しDBを変更しないことを検証する
func TestExecuteRefund_StripeError(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupCapturedPayment(t, ctx, pool)
	stripe.err = errors.New("stripe down")

	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(400), "失敗系", "admin-1"); err == nil {
		t.Fatalf("エラーが返らない")
	}
	q := sqlc.New(pool)
	pay, err := q.GetPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("get payment: %v", err)
	}
	if pay.RefundedJpy != 0 || string(pay.State) != "captured" {
		t.Fatalf("失敗時にDBが変更されている: refunded=%d state=%s", pay.RefundedJpy, pay.State)
	}
	entries, err := q.ListLedgerByPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("ledger list: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("失敗時に台帳へ記帳されている: %d件", len(entries))
	}
}

// TestExecuteRefund_NoPaymentIntent PaymentIntent未設定の決済への返金はエラーになることを検証する
func TestExecuteRefund_NoPaymentIntent(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	_, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	// stripe_payment_intent_id無しの決済を別途シード
	ids := idgen.NewDefault()
	prodID2 := ids.New()
	payID2 := ids.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO products (id, name, price_jpy, tokusho_snapshot) VALUES ($1,$2,$3,$4::jsonb)`,
		prodID2, "デモ2", int64(500), `{}`); err != nil {
		t.Fatalf("seed product: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO payments (id, product_id, amount_jpy, state) VALUES ($1,$2,$3,'captured'::payment_state)`,
		payID2, prodID2, int64(500)); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	if _, err := deps.ExecuteRefund(ctx, payID2, money.MustNew(100), "", "admin-1"); err == nil {
		t.Fatalf("PaymentIntent未設定でエラーが返らない")
	}
}

func TestExecuteRefund_ExceedsAmount(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(1001), "over", "admin-1")
	if !errors.Is(err, admin.ErrExceedsAmount) {
		t.Fatalf("err=%v want ErrExceedsAmount", err)
	}
}

func TestExecuteRefund_PaymentNotFound(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	_, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	_, err := deps.ExecuteRefund(ctx, "nonexistent-id", money.MustNew(100), "", "admin-1")
	if !errors.Is(err, admin.ErrPaymentNotFound) {
		t.Fatalf("err=%v want ErrPaymentNotFound", err)
	}
}

// Login/Refund HTTPハンドラのfake+HTTPテスト（CRAPカバレッジ用途を兼ねる）
func TestLogin_FullFlow(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	deps := &admin.Deps{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries: q, Sessions: admin.NewPGSessionStore(q, idgen.NewDefault()),
		IDs:          idgen.NewDefault(),
		LoginLimiter: admin.NewRateLimiter(time.Minute, 5),
		IPLimiter:    admin.NewRateLimiter(time.Minute, 20),
		SessionTTL:   time.Hour,
	}
	// ユーザー登録
	pw := "Sec$re-pass!"
	p := admin.DefaultArgon2Params()
	p.Memory = 8 * 1024
	p.Time = 1
	hash, _ := admin.HashPassword(pw, p)
	if _, err := q.CreateAdminUser(ctx, sqlc.CreateAdminUserParams{
		ID: idgen.NewDefault().New(), Email: "admin@example.com", PasswordHash: hash,
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	// 正しい認証
	form := "email=admin@example.com&password=" + pw
	r := newPOST(t, "/admin/login", form)
	rr := recordAndCall(deps.Login, r)
	if rr.Code != 303 {
		t.Fatalf("login status=%d body=%s", rr.Code, rr.Body.String())
	}
	if len(rr.Result().Cookies()) == 0 {
		t.Fatalf("session cookie未発行")
	}
	assertHardenedCookie(t, rr.Result().Cookies()[0])
	// 誤った認証
	rr2 := recordAndCall(deps.Login, newPOST(t, "/admin/login", "email=admin@example.com&password=wrong"))
	if rr2.Code != 401 {
		t.Fatalf("bad login status=%d", rr2.Code)
	}
}

// TestDashboard_ListsPayments 決済一覧が200で表示され決済IDが含まれることを検証する
func TestDashboard_ListsPayments(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)

	r := httptest.NewRequest("GET", "/admin/", nil)
	rr := recordAndCall(deps.Dashboard, r)
	if rr.Code != 200 {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), paymentID) {
		t.Fatalf("一覧に決済IDが無い")
	}
}

// TestEnsureInitialAdmin_CreatesOnceAndIdempotent 初期管理者が1回だけ作成され再実行しても重複しないことを検証する
func TestEnsureInitialAdmin_CreatesOnceAndIdempotent(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	if err := admin.EnsureInitialAdmin(ctx, q, idgen.NewDefault(), "boot@example.com", "Boot-secret1"); err != nil {
		t.Fatalf("create: %v", err)
	}
	u, err := q.GetAdminUserByEmail(ctx, "boot@example.com")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	ok, err := admin.VerifyPassword("Boot-secret1", u.PasswordHash)
	if err != nil || !ok {
		t.Fatalf("パスワード検証失敗: ok=%v err=%v", ok, err)
	}
	// 再実行しても重複作成もエラーもない
	if err := admin.EnsureInitialAdmin(ctx, q, idgen.NewDefault(), "boot@example.com", "Boot-secret1"); err != nil {
		t.Fatalf("2回目: %v", err)
	}
	// 未設定なら何もしない
	if err := admin.EnsureInitialAdmin(ctx, q, idgen.NewDefault(), "", ""); err != nil {
		t.Fatalf("未設定: %v", err)
	}
}

// 複数のタスクが同時に起動して同じ初期管理者を作っても、負けた側をエラーにしない
func TestEnsureInitialAdmin_ConcurrentStartsAllSucceed(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	for round := range 5 {
		email := fmt.Sprintf("race%d@example.com", round)
		errs := make(chan error, 2)
		for range 2 {
			go func() { errs <- admin.EnsureInitialAdmin(ctx, q, idgen.NewDefault(), email, "Boot-secret1") }()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
}

// 管理者がおらず初期パスワードも無ければ、誰もログインできないまま動かないようエラーにする
func TestEnsureInitialAdmin_FailsWhenNoAdminAndNoPassword(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	if err := admin.EnsureInitialAdmin(ctx, q, idgen.NewDefault(), "nobody@example.com", ""); err == nil {
		t.Fatal("管理者もパスワードも無いのにエラーにならない")
	}
	if err := admin.EnsureInitialAdmin(ctx, q, idgen.NewDefault(), "nobody@example.com", "Boot-secret1"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := admin.EnsureInitialAdmin(ctx, q, idgen.NewDefault(), "nobody@example.com", ""); err != nil {
		t.Fatalf("作成済みならパスワードを外してもよい: %v", err)
	}
}

// TestLogin_RateLimit_429Problem レート制限超過時にHTTP 429とProblem本文のstatusが一致することを検証する
func TestLogin_RateLimit_429Problem(t *testing.T) {
	pool := requirePG(t)
	q := sqlc.New(pool)
	deps := &admin.Deps{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries: q, Sessions: admin.NewPGSessionStore(q, idgen.NewDefault()),
		IDs:          idgen.NewDefault(),
		LoginLimiter: admin.NewRateLimiter(time.Minute, 5),
		IPLimiter:    admin.NewRateLimiter(time.Minute, 20),
		SessionTTL:   time.Hour,
	}
	var last *httptest.ResponseRecorder
	for i := 0; i < 6; i++ {
		last = recordAndCall(deps.Login, newPOST(t, "/admin/login", "email=rate@example.com&password=x"))
	}
	if last.Code != 429 {
		t.Fatalf("status=%d want 429", last.Code)
	}
	body := last.Body.String()
	if !strings.Contains(body, "/problems/rate-limited") {
		t.Fatalf("type URIが/problems/rate-limitedでない: %s", body)
	}
	if !strings.Contains(body, `"status":429`) {
		t.Fatalf("Problem本文のstatusが429でない: %s", body)
	}
}

// LoginFormのレンダリングを軽く叩く（CRAPカバレッジのため）
func TestLoginForm_Renders(t *testing.T) {
	deps := &admin.Deps{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	r := httptest.NewRequest("GET", "/admin/login", nil)
	rr := recordAndCall(deps.LoginForm, r)
	if rr.Code != 200 {
		t.Fatalf("status=%d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "管理者ログイン") {
		t.Fatalf("body=%s", body[:min(200, len(body))])
	}
}

// TestAdminHTTP_ErrorTranslation 業務エラーがRFC 9457のHTTPステータスへ変換されることを検証する
func TestAdminHTTP_ErrorTranslation(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupCapturedPayment(t, ctx, pool)

	// capturedへのキャプチャ → 遷移不可(409)
	r := newPOST(t, "/admin/payments/"+paymentID+"/capture", "")
	r.SetPathValue("payment_id", paymentID)
	if rr := recordAndCall(deps.Capture, r); rr.Code != 409 {
		t.Fatalf("capture invalid state status=%d want 409", rr.Code)
	}
	// 存在しない決済への返金 → 400
	r2 := newPOST(t, "/admin/payments/nonexistent/refund", "amount_jpy=100&refunded_jpy=0")
	r2.SetPathValue("payment_id", "nonexistent")
	if rr := recordAndCall(deps.Refund, r2); rr.Code != 400 {
		t.Fatalf("not found status=%d want 400", rr.Code)
	}
	// PSP停止 → 503
	stripe.err = stripeclient.ErrPSPUnavailable
	r3 := newPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=100&refunded_jpy=0")
	r3.SetPathValue("payment_id", paymentID)
	if rr := recordAndCall(deps.Refund, r3); rr.Code != 503 {
		t.Fatalf("psp unavailable status=%d want 503", rr.Code)
	}
	// その他のエラー → 500
	stripe.err = errors.New("unexpected")
	r4 := newPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=100&refunded_jpy=0")
	r4.SetPathValue("payment_id", paymentID)
	if rr := recordAndCall(deps.Refund, r4); rr.Code != 500 {
		t.Fatalf("internal status=%d want 500", rr.Code)
	}
}

// TestExecuteCapture_NoPaymentIntent PaymentIntent未設定のauthorized決済はキャプチャできないことを検証する
func TestExecuteCapture_NoPaymentIntent(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	_, deps, _, _ := setupPaymentInState(t, ctx, pool, "authorized")
	ids := idgen.NewDefault()
	prodID2 := ids.New()
	payID2 := ids.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO products (id, name, price_jpy, tokusho_snapshot) VALUES ($1,$2,$3,$4::jsonb)`,
		prodID2, "デモ2", int64(500), `{}`); err != nil {
		t.Fatalf("seed product: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO payments (id, product_id, amount_jpy, state) VALUES ($1,$2,$3,'authorized'::payment_state)`,
		payID2, prodID2, int64(500)); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	if _, err := deps.ExecuteCapture(ctx, payID2, "admin-1"); err == nil {
		t.Fatalf("PaymentIntent未設定でエラーが返らない")
	}
}

func TestRefund_HTTP_ExceedsAmount(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)

	form := "amount_jpy=9999&refunded_jpy=0&reason=over"
	r := newPOST(t, "/admin/payments/"+paymentID+"/refund", form)
	r.SetPathValue("payment_id", paymentID)
	// UserIDFromContextで空文字が返ってもOK（監査ログのactorが空になるだけ）
	rr := recordAndCall(deps.Refund, r)
	if rr.Code != 422 {
		t.Fatalf("status=%d want 422", rr.Code)
	}
}

func TestRateLimiter_Allow(t *testing.T) {
	t.Parallel()
	rl := admin.NewRateLimiter(time.Minute, 3)
	for range 3 {
		if !rl.Allow("k") {
			t.Fatalf("最初の3回は許容")
		}
	}
	if rl.Allow("k") {
		t.Fatalf("4回目は拒否")
	}
	// 別keyは影響を受けない
	if !rl.Allow("other") {
		t.Fatalf("独立key")
	}
}

func assertHardenedCookie(t *testing.T, c *http.Cookie) {
	t.Helper()
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie %s: Secure=%v HttpOnly=%v SameSite=%v", c.Name, c.Secure, c.HttpOnly, c.SameSite)
	}
}

func TestLogout_ExpiresSessionCookieWithSecureAttributes(t *testing.T) {
	pool := requirePG(t)
	q := sqlc.New(pool)
	deps := &admin.Deps{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries:  q,
		Sessions: admin.NewPGSessionStore(q, idgen.NewDefault()),
	}
	rr := recordAndCall(deps.Logout, newPOST(t, "/admin/logout", ""))
	if rr.Code != http.StatusSeeOther {
		t.Fatalf("logout status=%d", rr.Code)
	}
	cookies := rr.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != admin.SessionCookieName || cookies[0].MaxAge >= 0 {
		t.Fatalf("session cookieを失効させていない: %+v", cookies)
	}
	assertHardenedCookie(t, cookies[0])
}

// TestExecuteRefund_RecordsEvenIfClientDisconnectsAfterStripe Stripe返金の成功後に要求が取り消されても、DBへ記録することを検証する
func TestExecuteRefund_RecordsEvenIfClientDisconnectsAfterStripe(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, stripe := setupCapturedPayment(t, context.Background(), pool)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stripe.afterSuccess = cancel

	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "切断", "admin-1")
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	if res.RefundedJPY != 300 {
		t.Fatalf("res=%+v", res)
	}
	pay, err := sqlc.New(pool).GetPayment(context.Background(), paymentID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	if pay.RefundedJpy != 300 || pay.State != sqlc.PaymentStatePartiallyRefunded {
		t.Fatalf("DBに返金が記録されていない: refunded=%d state=%s", pay.RefundedJpy, pay.State)
	}
}

// TestExecuteCapture_RecordsEvenIfClientDisconnectsAfterStripe Stripeキャプチャの成功後に要求が取り消されても、DBへ記録することを検証する
func TestExecuteCapture_RecordsEvenIfClientDisconnectsAfterStripe(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, stripe := setupPaymentInState(t, context.Background(), pool, "authorized")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stripe.afterSuccess = cancel

	if _, err := deps.ExecuteCapture(ctx, paymentID, "admin-1"); err != nil {
		t.Fatalf("capture: %v", err)
	}
	pay, err := sqlc.New(pool).GetPayment(context.Background(), paymentID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	if pay.State != sqlc.PaymentStateCaptured {
		t.Fatalf("DBにキャプチャが記録されていない: state=%s", pay.State)
	}
}

// TestExecuteRefund_HugeAmountAfterPartialRefund_ExceedsWithoutCallingStripe 累計との和があふれる金額でも超過として弾き、Stripeを呼ばないことを検証する
func TestExecuteRefund_HugeAmountAfterPartialRefund_ExceedsWithoutCallingStripe(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupCapturedPayment(t, ctx, pool)
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(400), "一部", "admin-1"); err != nil {
		t.Fatalf("refund1: %v", err)
	}
	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(math.MaxInt64), "巨大", "admin-1")
	if !errors.Is(err, admin.ErrExceedsAmount) {
		t.Fatalf("err=%v want ErrExceedsAmount", err)
	}
	if len(stripe.seqs) != 1 {
		t.Fatalf("超過の金額でStripeを呼んだ: seqs=%v", stripe.seqs)
	}
}

// TestExecuteRefund_ConcurrentSameAmount_AppliesOnce 1つ目の返金がStripeから戻ってDBへ書く前に別の端末が同じ返金を送っても、
// 後の端末はStripeへ送らずに処理中で止まり、返金累計と監査ログを二重に記録しないことを検証する
func TestExecuteRefund_ConcurrentSameAmount_AppliesOnce(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupCapturedPayment(t, ctx, pool)
	// 1つ目がStripeから戻った直後、DBへ書く前に、別の端末の返金を割り込ませる
	stripe.afterSuccess = func() {
		stripe.afterSuccess = nil
		if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(400), "端末B", "admin-2"); !errors.Is(err, admin.ErrRefundInProgress) {
			t.Errorf("端末Bの返金: %v want ErrRefundInProgress", err)
		}
	}
	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(400), "端末A", "admin-1")
	if err != nil {
		t.Fatalf("端末Aの返金: %v", err)
	}
	if res.RefundedJPY != 400 || res.State != "partially_refunded" {
		t.Fatalf("res=%+v", res)
	}
	if strings.Join(intsToStrings(stripe.seqs), ",") != "1" {
		t.Fatalf("Stripeへ送った連番=%v want 1回だけ", stripe.seqs)
	}
	q := sqlc.New(pool)
	pay, err := q.GetPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	if pay.RefundedJpy != 400 {
		t.Fatalf("返金累計が二重に加算された: %d", pay.RefundedJpy)
	}
	logs, err := q.ListAuditLogs(ctx, 10)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	n := 0
	for _, l := range logs {
		if l.Action == "refund" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("返金の監査ログ=%d want 1", n)
	}
}

func intsToStrings(xs []int) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = strconv.Itoa(x)
	}
	return out
}

// TestExecuteRefund_OverRemainingAfterPartialRefund 一部返金の後、残額を超える金額は全額以下でも超過として弾くことを検証する
func TestExecuteRefund_OverRemainingAfterPartialRefund(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(400), "一部", "admin-1"); err != nil {
		t.Fatalf("refund1: %v", err)
	}
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(601), "残額超え", "admin-1"); !errors.Is(err, admin.ErrExceedsAmount) {
		t.Fatalf("err=%v want ErrExceedsAmount", err)
	}
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(600), "残額ちょうど", "admin-1"); err != nil {
		t.Fatalf("残額ちょうどの返金: %v", err)
	}
}

// TestExecuteRefund_RecordsEvenIfClientDisconnectsDuringStripe Stripeの呼び出し中に要求が取り消されても、返金をStripeへ送り切ってDBへ記録することを検証する
func TestExecuteRefund_RecordsEvenIfClientDisconnectsDuringStripe(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, stripe := setupCapturedPayment(t, context.Background(), pool)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stripe.during = cancel

	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "切断", "admin-1"); err != nil {
		t.Fatalf("refund: %v", err)
	}
	pay, err := sqlc.New(pool).GetPayment(context.Background(), paymentID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	if pay.RefundedJpy != 300 {
		t.Fatalf("DBに返金が記録されていない: refunded=%d", pay.RefundedJpy)
	}
}

// TestExecuteCapture_RecordsEvenIfClientDisconnectsDuringStripe Stripeの呼び出し中に要求が取り消されても、キャプチャをDBへ記録することを検証する
func TestExecuteCapture_RecordsEvenIfClientDisconnectsDuringStripe(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, stripe := setupPaymentInState(t, context.Background(), pool, "authorized")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stripe.during = cancel

	if _, err := deps.ExecuteCapture(ctx, paymentID, "admin-1"); err != nil {
		t.Fatalf("capture: %v", err)
	}
	pay, err := sqlc.New(pool).GetPayment(context.Background(), paymentID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	if pay.State != sqlc.PaymentStateCaptured {
		t.Fatalf("DBにキャプチャが記録されていない: state=%s", pay.State)
	}
}

// TestLogin_IPRateLimit_KeysOnProxyAppendedIP ログインのIP制限が、利用者の書けるX-Forwarded-Forの先頭や接続ごとのポートでなく、プロキシが足した末尾のIPで数えることを検証する
func TestLogin_IPRateLimit_KeysOnProxyAppendedIP(t *testing.T) {
	pool := requirePG(t)
	q := sqlc.New(pool)
	deps := &admin.Deps{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries: q, Sessions: admin.NewPGSessionStore(q, idgen.NewDefault()),
		IDs:          idgen.NewDefault(),
		LoginLimiter: admin.NewRateLimiter(time.Minute, 100),
		IPLimiter:    admin.NewRateLimiter(time.Minute, 3),
		SessionTTL:   time.Hour,
		ProxyHops:    1,
	}
	login := func(i int, proxyIP string) int {
		r := newPOST(t, "/admin/login", fmt.Sprintf("email=ip%d@example.com&password=x", i))
		r.RemoteAddr = fmt.Sprintf("10.0.0.5:%d", 40000+i)
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d, %s", i, proxyIP))
		return recordAndCall(deps.Login, r).Code
	}
	for i := range 3 {
		if code := login(i, "198.51.100.7"); code == http.StatusTooManyRequests {
			t.Fatalf("%d回目で429になった", i+1)
		}
	}
	if code := login(3, "198.51.100.7"); code != http.StatusTooManyRequests {
		t.Fatalf("同じ送信元の4回目が429でない: %d", code)
	}
	if code := login(4, "198.51.100.8"); code == http.StatusTooManyRequests {
		t.Fatalf("別の送信元まで429になった")
	}
}

// 画面を開いた後に返金累計が変わっていたら、Stripeへ送らずに409で画面を開き直すよう求める
func TestRefund_rejects_when_refunded_total_changed_since_page_load(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, stripe := setupCapturedPayment(t, ctx, pool)
	for _, tc := range []struct {
		body string
		want int
	}{
		{"amount_jpy=100&refunded_jpy=1", http.StatusConflict},
		{"amount_jpy=100", http.StatusBadRequest},
		{"amount_jpy=100&refunded_jpy=x", http.StatusBadRequest},
	} {
		r := newPOST(t, "/admin/payments/"+paymentID+"/refund", tc.body)
		r.SetPathValue("payment_id", paymentID)
		rr := recordAndCall(deps.Refund, r)
		if rr.Code != tc.want {
			t.Errorf("%s: status=%d want %d", tc.body, rr.Code, tc.want)
		}
		if !strings.Contains(rr.Body.String(), "画面を開き直して") {
			t.Errorf("body=%s", rr.Body.String())
		}
	}
	if len(stripe.seqs) != 0 {
		t.Fatalf("Stripeへ送った: %v", stripe.seqs)
	}
}

// 中継が2段（CloudFrontとALB）なら、末尾（CloudFrontのIP）が同じでも末尾から2番目の利用者ごとに数える
func TestLogin_IPRateLimit_HonorsProxyHops(t *testing.T) {
	pool := requirePG(t)
	q := sqlc.New(pool)
	deps := &admin.Deps{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries: q, Sessions: admin.NewPGSessionStore(q, idgen.NewDefault()),
		IDs:          idgen.NewDefault(),
		LoginLimiter: admin.NewRateLimiter(time.Minute, 100),
		IPLimiter:    admin.NewRateLimiter(time.Minute, 1),
		ProxyHops:    2,
		SessionTTL:   time.Hour,
	}
	login := func(i int, clientIP string) int {
		r := newPOST(t, "/admin/login", fmt.Sprintf("email=hop%d@example.com&password=x", i))
		r.Header.Set("X-Forwarded-For", clientIP+", 130.176.0.1")
		return recordAndCall(deps.Login, r).Code
	}
	if code := login(0, "198.51.100.7"); code == http.StatusTooManyRequests {
		t.Fatalf("1回目で429になった")
	}
	if code := login(1, "198.51.100.8"); code == http.StatusTooManyRequests {
		t.Fatalf("同じCloudFrontを通る別の利用者まで429になった")
	}
}
