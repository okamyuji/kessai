package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/httpx"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/config"
	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
	"github.com/okamyuji/kessai/internal/testsupport/pgcontainer"
	"github.com/okamyuji/kessai/web/templates"
)

func TestNewStripeClientUsesConfiguredMockURL(t *testing.T) {
	requests := make(chan string, 1)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"pi_mock","client_secret":"pi_mock_secret","status":"requires_payment_method","amount":1000}`))
	}))
	t.Cleanup(mock.Close)

	client := newStripeClient(config.Config{
		StripeSecretKey: "not-a-real-key",
		StripeMockURL:   mock.URL,
	}, breaker.New(breaker.DefaultConfig()))
	intent, err := client.CreatePaymentIntent(context.Background(), stripeclient.CreateIntentRequest{
		IdempotencyMaster: "master_mock_url_test",
		Amount:            money.MustNew(1000),
		CaptureMode:       "manual",
		Description:       "mock URL test",
	})
	if err != nil {
		t.Fatalf("CreatePaymentIntent: %v", err)
	}
	if request := <-requests; request != "POST /v1/payment_intents" {
		t.Fatalf("request = %q", request)
	}
	if intent.ID != "pi_mock" || intent.ClientSecret != "pi_mock_secret" {
		t.Fatalf("intent = %+v", intent)
	}
}

func TestNewAdminMuxRequiresLoginForProtectedRoutes(t *testing.T) {
	eventsCalled := false
	mux := newAdminMux(&admin.Deps{}, func(http.ResponseWriter, *http.Request) { eventsCalled = true })
	routes := []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/events"},
		{http.MethodGet, "/events/stream"},
		{http.MethodGet, "/payments/p1"},
		{http.MethodPost, "/payments/p1/refund"},
		{http.MethodPost, "/payments/p1/capture"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
				t.Fatalf("未ログインはログイン画面へ送るべき: code=%d location=%q", rec.Code, rec.Header().Get("Location"))
			}
		})
	}
	if eventsCalled {
		t.Fatal("未ログインでイベント配信を始めてはいけない")
	}
}

type fixedSessions struct{}

func (fixedSessions) CreateSession(context.Context, string, time.Duration) (string, error) {
	return "sid", nil
}
func (fixedSessions) LookupSession(context.Context, string) (string, error) { return "admin-1", nil }
func (fixedSessions) DestroySession(context.Context, string) error          { return nil }

func TestNewAdminMuxRoutesEventsStreamToSSEHandler(t *testing.T) {
	eventsCalled := false
	mux := newAdminMux(&admin.Deps{Sessions: fixedSessions{}}, func(http.ResponseWriter, *http.Request) { eventsCalled = true })
	req := httptest.NewRequest(http.MethodGet, "/events/stream", nil)
	req.AddCookie(&http.Cookie{Name: admin.SessionCookieName, Value: "sid", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if !eventsCalled {
		t.Fatal("ログイン済みの GET /events/stream はSSEハンドラへ届くべき")
	}
}

type pathLogger struct{ paths []any }

func (l *pathLogger) Info(_ string, args ...any) { l.paths = append(l.paths, args...) }

func TestRunMigrations_SkipsMissingConfiguredPathAndUsesRepositoryDir(t *testing.T) {
	ctx := context.Background()
	pg, err := pgcontainer.Start(ctx)
	if err != nil {
		t.Skipf("PostgreSQLコンテナを起動できない: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop(ctx) })
	t.Setenv("KESSAI_MIGRATIONS_PATH", filepath.Join(t.TempDir(), "missing"))
	t.Chdir("../..")

	lg := &pathLogger{}
	if err := runMigrations(pg.DSN(), lg); err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	if len(lg.paths) != 2 || lg.paths[1] != "db/migrations" {
		t.Fatalf("適用したパス: %v", lg.paths)
	}
}

func TestRunMigrations_ReturnsErrorWhenNoCandidateExists(t *testing.T) {
	t.Setenv("KESSAI_MIGRATIONS_PATH", filepath.Join(t.TempDir(), "missing"))
	t.Chdir(t.TempDir())

	lg := &pathLogger{}
	if err := runMigrations("postgres://127.0.0.1:1/none?sslmode=disable", lg); err == nil {
		t.Fatal("候補がすべて無いのにエラーを返さない")
	}
	if len(lg.paths) != 0 {
		t.Fatalf("適用していないのにログを出した: %v", lg.paths)
	}
}

func TestNewPublicHandler_limits_pay_route_per_client_ip(t *testing.T) {
	lim, ok := withPSPLimiter(httpx.CheckoutDeps{}).PSPLimiter.(*admin.RateLimiter)
	if !ok {
		t.Fatal("PSPLimiterが未設定")
	}
	if w, n := lim.Limits(); w != time.Minute || n != 30 {
		t.Fatalf("上限は1分30回: %v %d", w, n)
	}
	// 接続できないDBでも制限の判定はDBより前なので、31回目だけが429になる
	pool, err := pgxpool.New(context.Background(), "postgres://kessai@127.0.0.1:1/kessai?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h := newPublicHandler(httpx.CheckoutDeps{Logger: slog.New(slog.DiscardHandler), Queries: sqlc.New(pool)}, []byte(strings.Repeat("k", 32)))
	for i := 1; i <= 31; i++ {
		req := httptest.NewRequest(http.MethodGet, "/pay/p1", nil)
		req.RemoteAddr = "198.51.100.7:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if limited := rec.Code == http.StatusTooManyRequests; limited != (i == 31) {
			t.Fatalf("%d回目: status=%d", i, rec.Code)
		}
	}
}

func TestLoginLimiters_use_account_and_ip_limits(t *testing.T) {
	if w, n := newLoginLimiter().Limits(); w != 15*time.Minute || n != 5 {
		t.Errorf("アカウント単位は15分5回: %v %d", w, n)
	}
	if w, n := newLoginIPLimiter().Limits(); w != 15*time.Minute || n != 20 {
		t.Errorf("IP単位は15分20回: %v %d", w, n)
	}
}

// 設定の段数が、ログインと公開ルートの両方の回数制限へ渡ることを確かめる
func TestNewDeps_PassTrustedProxyHops(t *testing.T) {
	cfg := config.Config{TrustedProxyHops: 2, StripePublishableKey: "pk_test_x"}
	c := core{lg: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if got := newAdminDeps(cfg, c).ProxyHops; got != 2 {
		t.Fatalf("admin.Deps.ProxyHops=%d want 2", got)
	}
	if got := newCheckoutDeps(cfg, c, templates.TokushoSnapshot{}, nil, nil).ProxyHops; got != 2 {
		t.Fatalf("httpx.CheckoutDeps.ProxyHops=%d want 2", got)
	}
}
