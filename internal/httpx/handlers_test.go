package httpx_test

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/httpx"
	"github.com/okamyuji/kessai/internal/httpx/httpxproto"
	"github.com/okamyuji/kessai/internal/payment"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
	"github.com/okamyuji/kessai/internal/testsupport/pgcontainer"
	"github.com/okamyuji/kessai/web/templates"
)

var sharedPG *pgcontainer.Container

func TestMain(m *testing.M) {
	if os.Getenv("KESSAI_SKIP_INTEGRATION") != "" {
		os.Exit(m.Run())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c, err := pgcontainer.Start(ctx)
	if err != nil {
		log.Printf("pgcontainer未起動でスキップ: %v", err)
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
		t.Skip("testcontainers未起動のためスキップ")
	}
	if err := sharedPG.Reset(context.Background()); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	return sharedPG.Pool()
}

type stubStripe struct {
	callCount     int
	retrieveCalls int
	retrieveErr   error
}

func (s *stubStripe) RetrievePaymentIntent(_ context.Context, id string) (*stripeclient.Intent, error) {
	s.retrieveCalls++
	if s.retrieveErr != nil {
		return nil, s.retrieveErr
	}
	return &stripeclient.Intent{ID: id, ClientSecret: "cs_retrieved_" + id, Status: "requires_payment_method"}, nil
}

func (s *stubStripe) CreatePaymentIntent(_ context.Context, req stripeclient.CreateIntentRequest) (*stripeclient.Intent, error) {
	s.callCount++
	return &stripeclient.Intent{
		ID:           "pi_" + req.IdempotencyMaster,
		ClientSecret: "cs_" + req.IdempotencyMaster,
		Status:       "requires_confirmation",
		AmountJPY:    req.Amount.Int64(),
	}, nil
}
func (s *stubStripe) CapturePaymentIntent(context.Context, stripeclient.CaptureRequest) (*stripeclient.Intent, error) {
	return nil, nil
}
func (*stubStripe) ListRefunds(context.Context, string) ([]stripeclient.Refund, error) {
	return nil, nil
}

func (*stubStripe) GetRefund(context.Context, string) (*stripeclient.Refund, error) {
	return nil, nil
}

func (s *stubStripe) Refund(context.Context, stripeclient.RefundRequest) (*stripeclient.Refund, error) {
	return nil, nil
}

func newServer(t *testing.T, pool *pgxpool.Pool, opts ...func(*httpx.CheckoutDeps)) (*httptest.Server, *stubStripe) {
	t.Helper()
	q := sqlc.New(pool)
	store := payment.NewPGStore(pool, q)
	sc := &stubStripe{}
	uc := payment.NewUseCase(store, sc, idgen.NewDefault(), "manual", time.Hour)
	deps := httpx.CheckoutDeps{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries: q,
		UseCase: uc,
		Stripe:  sc,
		IDGen:   idgen.NewDefault(),
		PubKey:  "pk_test_dummy",
		Tokusho: templates.TokushoSnapshot{
			Portion: "デモ1点", PriceWithShipping: "1,000円（送料無料）",
			PaymentTiming: "クレジット即時", DeliveryTiming: "決済完了と同時",
			WithdrawalAndReturns: "キャンセル不可",
		},
	}
	for _, o := range opts {
		o(&deps)
	}
	key := []byte("test-key-that-is-32-bytes-long!!01")
	h := httpx.NewMux(deps, key, "../../web/static")
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, sc
}

func seedProduct(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	ids := idgen.NewDefault()
	productID := ids.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO products (id, name, price_jpy, tokusho_snapshot) VALUES ($1,$2,$3,$4::jsonb)`,
		productID, "デモ", int64(1000), `{}`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return productID
}

func newClient(t *testing.T) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	// redirectを追跡しない（302の宛先を検証したいテスト向け）
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// GET / でCheckoutPageが返り、CSRFトークンが埋め込まれていること
func TestGetIndex_HasCSRFAndPrice(t *testing.T) {
	pool := requirePG(t)
	seedProduct(t, context.Background(), pool)
	srv, _ := newServer(t, pool)
	c := newClient(t)

	resp, err := c.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	s := string(body)
	if !strings.Contains(s, "1,000円") {
		t.Fatalf("価格が表示されていない: %q", s[:min(200, len(s))])
	}
	if !strings.Contains(s, "name=\""+httpxproto.CSRFFormField+"\"") {
		t.Fatalf("CSRF hidden inputが無い")
	}
	if resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("CSPヘッダが無い")
	}
	var csrf *http.Cookie
	for _, ck := range resp.Cookies() {
		if ck.Name == httpx.CSRFCookieName {
			csrf = ck
		}
	}
	if csrf == nil || !csrf.Secure || !csrf.HttpOnly || csrf.SameSite != http.SameSiteLaxMode {
		t.Fatalf("CSRF cookieの属性が不足: %+v", csrf)
	}
}

// CSRFトークン未添付POSTは401
func TestPostCheckout_NoCSRF_401(t *testing.T) {
	pool := requirePG(t)
	productID := seedProduct(t, context.Background(), pool)
	srv, _ := newServer(t, pool)
	c := newClient(t)
	// Cookieを取得
	_, _ = c.Get(srv.URL + "/")

	form := url.Values{"product_id": {productID}}
	req, _ := http.NewRequest("POST", srv.URL+"/checkout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status=%d want 401", resp.StatusCode)
	}
}

// CSRFトークン付きPOSTは303 See Other → /pay/{payment_id}
func TestPostCheckout_WithCSRF_303ToConfirm(t *testing.T) {
	pool := requirePG(t)
	productID := seedProduct(t, context.Background(), pool)
	srv, stripe := newServer(t, pool)
	c := newClient(t)
	// 最初のGETでCSRFトークンをCookieとフォーム側に取り込む
	getResp, err := c.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = getResp.Body.Close() }()
	body, _ := io.ReadAll(getResp.Body)
	token := extractCSRFToken(string(body))
	if token == "" {
		t.Fatalf("CSRF tokenが取得できない")
	}
	form := url.Values{"product_id": {productID}, "idempotency_key": {extractIdempotencyKey(string(body))}, httpxproto.CSRFFormField: {token}}
	req, _ := http.NewRequest("POST", srv.URL+"/checkout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status=%d want 303", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/pay/") {
		t.Fatalf("Location=%q", loc)
	}
	if stripe.callCount != 1 {
		t.Fatalf("Stripe呼び出し数=%d want 1", stripe.callCount)
	}
}

// TestGetConfirm_UnknownID_400 存在しない決済IDの/pay/は500でなく400のProblem Detailsになることを検証する
func TestGetConfirm_UnknownID_400(t *testing.T) {
	pool := requirePG(t)
	seedProduct(t, context.Background(), pool)
	srv, _ := newServer(t, pool)
	c := newClient(t)
	resp, err := c.Get(srv.URL + "/pay/NONEXISTENT-PAYMENT-ID-0000")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s want 400", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "/problems/validation") {
		t.Fatalf("Problem Detailsでない: %s", body)
	}
}

// TestGetConfirm_ExpiredIdempotencyKey_400 冪等性キー行が削除済みの決済の/pay/は400になることを検証する
func TestGetConfirm_ExpiredIdempotencyKey_400(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	productID := seedProduct(t, ctx, pool)
	srv, _ := newServer(t, pool)
	// 冪等性キー行を持たない決済を直接シード（キー期限切れ削除後の状態を再現）
	payID := idgen.NewDefault().New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO payments (id, product_id, amount_jpy, state, stripe_payment_intent_id) VALUES ($1,$2,$3,'created'::payment_state,$4)`,
		payID, productID, int64(1000), "pi_orphan"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	resp, err := newClient(t).Get(srv.URL + "/pay/" + payID)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status=%d want 400", resp.StatusCode)
	}
}

// TestAdminLogin_FirstVisit_Succeeds Cookie無しの初回訪問でもログインフォームのCSRFトークンが有効で、
// そのままログインできることを検証する（管理画面へ直行した訪問者のフロー）
func TestAdminLogin_FirstVisit_Succeeds(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	if err := admin.EnsureInitialAdmin(ctx, q, idgen.NewDefault(), "first@example.com", "First-secret1"); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	adminDeps := &admin.Deps{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries: q, Sessions: admin.NewPGSessionStore(q, idgen.NewDefault()),
		IDs:          idgen.NewDefault(),
		LoginLimiter: admin.NewRateLimiter(time.Minute, 5),
		IPLimiter:    admin.NewRateLimiter(time.Minute, 20),
		SessionTTL:   time.Hour,
	}
	adminMux := http.NewServeMux()
	adminMux.HandleFunc("GET /login", adminDeps.LoginForm)
	adminMux.HandleFunc("POST /login", adminDeps.Login)

	store := payment.NewPGStore(pool, q)
	uc := payment.NewUseCase(store, &stubStripe{}, idgen.NewDefault(), "manual", time.Hour)
	deps := httpx.CheckoutDeps{
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Queries: q, UseCase: uc, IDGen: idgen.NewDefault(),
		PubKey: "pk_test_dummy", AdminMux: adminMux,
	}
	key := []byte("test-key-that-is-32-bytes-long!!01")
	srv := httptest.NewServer(httpx.NewMux(deps, key, "../../web/static"))
	t.Cleanup(srv.Close)

	c := newClient(t)
	// 初回GET（このリクエストにはCSRF Cookieが載っていない）
	resp, err := c.Get(srv.URL + "/admin/login")
	if err != nil {
		t.Fatalf("GET login: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	token := extractCSRFToken(string(body))
	if token == "" {
		t.Fatalf("初回訪問のログインフォームにCSRFトークンが埋まっていない")
	}
	form := url.Values{"email": {"first@example.com"}, "password": {"First-secret1"}, httpxproto.CSRFFormField: {token}}
	req, _ := http.NewRequest("POST", srv.URL+"/admin/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	post, err := c.Do(req)
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	defer func() { _ = post.Body.Close() }()
	if post.StatusCode != http.StatusSeeOther {
		b, _ := io.ReadAll(post.Body)
		t.Fatalf("login status=%d body=%s", post.StatusCode, b)
	}
}

// extractIdempotencyKey CheckoutPageのhidden inputから冪等性キーを取り出す
func extractIdempotencyKey(html string) string {
	needle := "name=\"idempotency_key\" value=\""
	i := strings.Index(html, needle)
	if i < 0 {
		return ""
	}
	j := i + len(needle)
	k := strings.Index(html[j:], "\"")
	if k < 0 {
		return ""
	}
	return html[j : j+k]
}

// TestPostCheckout_DoubleSubmit_OnePayment 同じフォームを2回送信しても決済が1件しか作られないことを検証する
func TestPostCheckout_DoubleSubmit_OnePayment(t *testing.T) {
	pool := requirePG(t)
	productID := seedProduct(t, context.Background(), pool)
	srv, stripe := newServer(t, pool)
	c := newClient(t)
	getResp, err := c.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer func() { _ = getResp.Body.Close() }()
	body, _ := io.ReadAll(getResp.Body)
	token := extractCSRFToken(string(body))
	idemKey := extractIdempotencyKey(string(body))
	if idemKey == "" {
		t.Fatalf("フォームに冪等性キーのhidden inputが無い")
	}
	form := url.Values{
		"product_id":             {productID},
		"idempotency_key":        {idemKey},
		httpxproto.CSRFFormField: {token},
	}
	post := func() *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+"/checkout", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		return resp
	}
	resp1 := post()
	defer func() { _ = resp1.Body.Close() }()
	loc1 := resp1.Header.Get("Location")
	resp2 := post()
	defer func() { _ = resp2.Body.Close() }()
	loc2 := resp2.Header.Get("Location")
	if resp1.StatusCode != http.StatusSeeOther || resp2.StatusCode != http.StatusSeeOther {
		t.Fatalf("status=%d,%d want 303,303", resp1.StatusCode, resp2.StatusCode)
	}
	if loc1 == "" || loc1 != loc2 {
		t.Fatalf("Location不一致: %q vs %q", loc1, loc2)
	}
	if stripe.callCount != 1 {
		t.Fatalf("Stripe呼び出し数=%d want 1", stripe.callCount)
	}
}

// TestPostCheckout_InvalidIdempotencyKey_400 ULID形式でない冪等性キーは400になることを検証する
func TestPostCheckout_InvalidIdempotencyKey_400(t *testing.T) {
	pool := requirePG(t)
	productID := seedProduct(t, context.Background(), pool)
	srv, _ := newServer(t, pool)
	c := newClient(t)
	getResp, err := c.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer func() { _ = getResp.Body.Close() }()
	body, _ := io.ReadAll(getResp.Body)
	token := extractCSRFToken(string(body))
	for _, bad := range []string{"", "short", "lowercase-not-ulid-26chars", strings.Repeat("!", 26)} {
		form := url.Values{
			"product_id":             {productID},
			"idempotency_key":        {bad},
			httpxproto.CSRFFormField: {token},
		}
		req, _ := http.NewRequest("POST", srv.URL+"/checkout", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("key=%q status=%d want 400", bad, resp.StatusCode)
		}
	}
}

// POST /checkout の303を追跡して /pay/{id} を取得し、confirmページのHTMLが返ることを確認
func TestGetConfirm_ShowsPaymentIntentAndCSP(t *testing.T) {
	pool := requirePG(t)
	productID := seedProduct(t, context.Background(), pool)
	srv, _ := newServer(t, pool)
	c := newClient(t)
	loc := createPaymentViaCheckout(t, c, srv.URL, productID)

	confResp, err := c.Get(srv.URL + loc)
	if err != nil {
		t.Fatalf("GET confirm: %v", err)
	}
	defer func() { _ = confResp.Body.Close() }()
	if confResp.StatusCode != 200 {
		t.Fatalf("confirm status=%d", confResp.StatusCode)
	}
	confBody, _ := io.ReadAll(confResp.Body)
	s := string(confBody)
	if !strings.Contains(s, "id=\"payment-element\"") {
		t.Fatalf("confirm ページに payment-element が無い: %q", s[:min(400, len(s))])
	}
	if !strings.Contains(s, "data-client-secret=\"cs_retrieved_pi_") {
		t.Fatalf("confirm ページにStripeのclient_secretが無い: %q", s[:min(1000, len(s))])
	}
	if confResp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("confirm ページに CSPが無い")
	}
}

// createPaymentViaCheckout トップページのフォームで決済を作り、/pay/{id} のパスを返す
func createPaymentViaCheckout(t *testing.T, c *http.Client, base, productID string) string {
	t.Helper()
	getResp, err := c.Get(base + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer func() { _ = getResp.Body.Close() }()
	body, _ := io.ReadAll(getResp.Body)
	form := url.Values{"product_id": {productID}, "idempotency_key": {extractIdempotencyKey(string(body))}, httpxproto.CSRFFormField: {extractCSRFToken(string(body))}}
	req, _ := http.NewRequest("POST", base+"/checkout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postResp, err := c.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = postResp.Body.Close() }()
	return postResp.Header.Get("Location")
}

func TestGetConfirm_PSPUnavailable_503(t *testing.T) {
	pool := requirePG(t)
	productID := seedProduct(t, context.Background(), pool)
	srv, sc := newServer(t, pool)
	c := newClient(t)
	loc := createPaymentViaCheckout(t, c, srv.URL, productID)

	sc.retrieveErr = stripeclient.ErrPSPUnavailable
	resp, err := c.Get(srv.URL + loc)
	if err != nil {
		t.Fatalf("GET confirm: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "/problems/psp-unavailable") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
}

// PaymentIntent IDの保存後にスナップショットの保存が失敗した決済は、確認ページを出さない
func TestGetConfirm_SnapshotMissing_DoesNotRetrieveFromStripe(t *testing.T) {
	pool := requirePG(t)
	productID := seedProduct(t, context.Background(), pool)
	srv, sc := newServer(t, pool)
	c := newClient(t)
	loc := createPaymentViaCheckout(t, c, srv.URL, productID)
	if _, err := pool.Exec(context.Background(), `UPDATE idempotency_keys SET response_snapshot = NULL`); err != nil {
		t.Fatalf("clear snapshot: %v", err)
	}

	resp, err := c.Get(srv.URL + loc)
	if err != nil {
		t.Fatalf("GET confirm: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusInternalServerError || sc.retrieveCalls != 0 {
		t.Fatalf("status=%d retrieveCalls=%d", resp.StatusCode, sc.retrieveCalls)
	}
}

// エクスポート済み薄ラッパを直接呼んで分類ロジックを網羅する
func TestClassifyPaymentError_AllBranches(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		err    error
		status int
		detail string
	}{
		{"conflict", payment.ErrIdempotencyConflict, 409, "同じ冪等キーで内容の異なる要求が送られた"},
		{"in-progress", payment.ErrIdempotencyInProgress, 409, "同じ冪等キーの先行処理がまだ終わっていない"},
		{"psp-unavailable", stripeclient.ErrPSPUnavailable, 503, "決済代行が一時的に利用できない。時間を置いて再試行する"},
		{"internal", errors.New("unknown"), 500, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			httpx.TranslatePaymentErrorForTest(rec, slog.New(slog.NewTextHandler(io.Discard, nil)), tc.err)
			if rec.Code != tc.status {
				t.Fatalf("status=%d want %d", rec.Code, tc.status)
			}
			if tc.detail != "" && !strings.Contains(rec.Body.String(), `"detail":"`+tc.detail+`"`) {
				t.Fatalf("body=%s want detail %q", rec.Body.String(), tc.detail)
			}
		})
	}
}

// classifyPaymentError の分類パスを直接検証
func TestClassifyPaymentError_ViaHTTP(t *testing.T) {
	// httpx.classifyPaymentError は private だが、handler経由で挙動を確認する。
	// ここではhttptest.NewRecorderで translatePaymentError を実質検証するため、
	// 誤ったproductIDを送ってValidation経路をカバーする（他は既存テストでカバー）。
	pool := requirePG(t)
	srv, _ := newServer(t, pool)
	c := newClient(t)
	_, _ = c.Get(srv.URL + "/") // CSRF Cookie発行
	form := url.Values{"product_id": {"nonexistent-id"}}
	// CSRFトークンをGET応答から抜く
	getResp, _ := c.Get(srv.URL + "/")
	defer func() { _ = getResp.Body.Close() }()
	body, _ := io.ReadAll(getResp.Body)
	form.Set(httpxproto.CSRFFormField, extractCSRFToken(string(body)))
	req, _ := http.NewRequest("POST", srv.URL+"/checkout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 400 {
		t.Fatalf("status=%d 400番台を期待", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/problem+json" && !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type=%q エラー応答として妥当な形式ではない", ct)
	}
}

func extractCSRFToken(html string) string {
	needle := "name=\"" + httpxproto.CSRFFormField + "\" value=\""
	i := strings.Index(html, needle)
	if i < 0 {
		return ""
	}
	j := i + len(needle)
	k := strings.Index(html[j:], "\"")
	if k < 0 {
		return ""
	}
	return html[j : j+k]
}

// allowN 先頭n回だけ許し、渡された鍵を記録する
type allowN struct {
	n    int
	keys []string
}

func (l *allowN) Allow(key string) bool {
	l.keys = append(l.keys, key)
	return len(l.keys) <= l.n
}

// TestPSPRoutes_RateLimitedByClientIP Stripeを呼ぶ公開ルートが送信元IPごとに制限され、超えたらStripeを呼ばずに429を返すことを検証する
func TestPSPRoutes_RateLimitedByClientIP(t *testing.T) {
	pool := requirePG(t)
	productID := seedProduct(t, context.Background(), pool)
	lim := &allowN{n: 1}
	srv, sc := newServer(t, pool, func(d *httpx.CheckoutDeps) { d.PSPLimiter = lim })
	c := newClient(t)
	loc := createPaymentViaCheckout(t, c, srv.URL, productID)
	if loc == "" {
		t.Fatalf("1回目のPOST /checkoutが通らない")
	}

	resp, err := c.Get(srv.URL + loc)
	if err != nil {
		t.Fatalf("GET confirm: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body), "/problems/rate-limited") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	if sc.retrieveCalls != 0 {
		t.Fatalf("制限中にStripeを呼んだ: %d", sc.retrieveCalls)
	}
	if strings.Join(lim.keys, ",") != "127.0.0.1,127.0.0.1" {
		t.Fatalf("鍵=%v", lim.keys)
	}
}

// TestPSPRoutes_RateLimitKeyHonorsProxyHops 中継が2段（CloudFrontとALB）なら、X-Forwarded-Forの末尾から2番目を鍵にすることを検証する
func TestPSPRoutes_RateLimitKeyHonorsProxyHops(t *testing.T) {
	pool := requirePG(t)
	lim := &allowN{n: 0}
	srv, _ := newServer(t, pool, func(d *httpx.CheckoutDeps) { d.PSPLimiter = lim; d.ProxyHops = 2 })
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/pay/01MA63EYE728WFP2EM6GJ7SKP3", nil)
	req.Header.Set("X-Forwarded-For", "203.0.113.99, 198.51.100.7, 130.176.0.1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || strings.Join(lim.keys, ",") != "198.51.100.7" {
		t.Fatalf("status=%d 鍵=%v", resp.StatusCode, lim.keys)
	}
}

// TestPostCheckout_ClosedUntilWebhookSecretIsSet 署名シークレットが例の値のままの間は、Webhookを受けられないので購入を始めない
func TestPostCheckout_ClosedUntilWebhookSecretIsSet(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	productID := seedProduct(t, ctx, pool)
	srv, _ := newServer(t, pool, func(d *httpx.CheckoutDeps) { d.CheckoutClosed = true })
	c := newClient(t)
	getResp, err := c.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer func() { _ = getResp.Body.Close() }()
	body, _ := io.ReadAll(getResp.Body)
	form := url.Values{
		"product_id": {productID}, "idempotency_key": {extractIdempotencyKey(string(body))},
		httpxproto.CSRFFormField: {extractCSRFToken(string(body))},
	}
	req, _ := http.NewRequest("POST", srv.URL+"/checkout", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.Do(req)

	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(got), "/problems/checkout-unavailable") {
		t.Fatalf("status=%d body=%s", resp.StatusCode, got)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payments`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("決済が作られた: n=%d err=%v", n, err)
	}
}

// TestWebhook_RefusedUntilWebhookSecretIsSet 例の値は公開されているので、それで署名した偽の通知を受け付けない
func TestWebhook_RefusedUntilWebhookSecretIsSet(t *testing.T) {
	pool := requirePG(t)
	called := false
	srv, _ := newServer(t, pool, func(d *httpx.CheckoutDeps) {
		d.CheckoutClosed = true
		d.WebhookHandler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	})

	resp, err := http.Post(srv.URL+"/webhooks/stripe", "application/json", strings.NewReader(`{}`))

	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable || called {
		t.Fatalf("status=%d handler_called=%v want 503/false", resp.StatusCode, called)
	}
}
