// kessai HTTPサーバのエントリポイントです。
// 起動時に環境変数から設定を読み込み、DB接続・Stripeクライアント・HTTPルータを組み立てて listen します。
package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	stripe "github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/housekeeping"
	"github.com/okamyuji/kessai/internal/httpx"
	"github.com/okamyuji/kessai/internal/outbox"
	"github.com/okamyuji/kessai/internal/payment"
	"github.com/okamyuji/kessai/internal/payment/outboxhandler"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/config"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/logger"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
	"github.com/okamyuji/kessai/internal/webhook"
	"github.com/okamyuji/kessai/web/templates"
)

func main() {
	// .envがあればロード（本番相当ではシークレットマネージャで注入する想定）
	_ = godotenv.Load()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("設定読込失敗: %v", err)
	}
	lg := logger.New(cfg.LogLevel, os.Stdout)

	// 起動時にマイグレーション適用（ECS/K8s共通で使える方式）
	if err := runMigrations(cfg.DatabaseURL, lg); err != nil {
		lg.Error("マイグレーション失敗", "err", err)
		os.Exit(1)
	}

	pool, err := pgxpool.New(context.Background(), cfg.DatabaseURL)
	if err != nil {
		lg.Error("DB接続失敗", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	q := sqlc.New(pool)
	store := payment.NewPGStore(pool, q)
	br := breaker.New(breaker.DefaultConfig())
	sc := newStripeClient(cfg, br)
	uc := payment.NewUseCase(store, sc, idgen.NewDefault(), cfg.CaptureMode, time.Hour)

	tokusho := templates.TokushoSnapshot{
		Portion:              "デジタルコンテンツ1点",
		PriceWithShipping:    "商品ページに表示（送料無料）",
		PaymentTiming:        "クレジットカード（購入手続き時に決済）",
		DeliveryTiming:       "決済完了と同時",
		ApplicationPeriod:    "",
		WithdrawalAndReturns: "商品の性質上、購入後のキャンセルは受け付けません",
	}

	// SSEハブ
	sseHub := httpx.NewSSEHub(lg, 32)

	// Webhook受信
	webhookRecv := webhook.New(lg, pool, q, idgen.NewDefault(), cfg.StripeWebhookSecret)
	webhookRecv.AfterStore = func() { sseHub.Publish("webhook.received", "{}") }

	// 初期管理者の作成（FR-D3）。ADMIN_EMAILとADMIN_INITIAL_PASSWORDが揃っていて未作成のときのみ作成。
	// 失敗したまま動くとヘルスチェックは通るのに誰もログインできないので、起動を止めて再起動で再試行させる
	if err := admin.EnsureInitialAdmin(context.Background(), q, idgen.NewDefault(), cfg.AdminEmail, cfg.AdminInitialPassword); err != nil {
		lg.Error("初期管理者の作成に失敗", "err", err)
		os.Exit(1)
	}

	c := core{lg: lg, q: q, sc: sc, uc: uc, store: store, br: br}
	adminDeps := newAdminDeps(cfg, c)
	adminMux := newAdminMux(adminDeps, sseHub.Handler)
	handler := newPublicHandler(newCheckoutDeps(cfg, c, tokusho, webhookRecv, adminMux), []byte(cfg.SessionSigningKey))

	// Outbox リレー・housekeeping を goroutine で起動
	obxHandler := outboxhandler.New(q, uc, store, idgen.NewDefault(), lg)
	obxHandler.Refunds = adminDeps
	relay := outbox.New(pool, q, obxHandler.Handle, lg)
	relay.Prepare = obxHandler.Prepare
	// コミット後に通知する。コミット前だと、画面が取り直しても古い状態が見える
	relay.AfterCommit = func() { sseHub.Publish("outbox.updated", "{}") }
	hkRunner := housekeeping.New(q, &housekeeping.PoolAdapter{Pool: pool}, idgen.NewDefault(), lg,
		housekeeping.ExpiryPolicy{CheckoutExpiryMinutes: cfg.CheckoutExpiryMinutes, AuthExpiryDays: cfg.AuthExpiryDays})

	bgCtx, bgCancel := context.WithCancel(context.Background())
	go relay.Loop(bgCtx, 2*time.Second)
	go func() {
		tick := time.NewTicker(1 * time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-tick.C:
				if res, err := hkRunner.RunOnce(bgCtx); err != nil {
					lg.Error("housekeeping", "err", err)
				} else if res.ExpiredCreated+res.ExpiredAuthorized+res.DeletedIdempotency > 0 {
					lg.Info("housekeeping", "result", res)
				}
			}
		}
	}()

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// 起動
	shutdownCh := make(chan os.Signal, 1)
	signal.Notify(shutdownCh, os.Interrupt, syscall.SIGTERM)
	if cfg.WebhookSecretPending() {
		lg.Warn("STRIPE_WEBHOOK_SECRETが例の値のままなので購入を受け付けない。Stripeに送信先を登録して署名シークレットを設定する")
	}
	lg.Info("listen", "addr", cfg.HTTPAddr)
	if !serve(srv, lg, shutdownCh, bgCancel) {
		os.Exit(1)
	}
}

// serve 停止の合図か待ち受けの失敗まで待ち、裏の処理を止めてからグレースフルに停止します。
// 待ち受けに失敗したときはfalseを返し、呼び出し側が0以外で終了できるようにします。
func serve(srv *http.Server, lg *slog.Logger, shutdownCh <-chan os.Signal, stopBackground func()) bool {
	listenFailed := make(chan struct{})
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			lg.Error("listen失敗", "err", err)
			close(listenFailed)
		}
	}()
	ok := true
	select {
	case <-shutdownCh:
	case <-listenFailed:
		ok = false
	}

	stopBackground()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		lg.Error("shutdown失敗", "err", err)
	}
	lg.Info("stopped")
	return ok
}

// runMigrations db/migrations をfile://で適用します。冪等（既適用ならNoChange）。
// ECS/コンテナ環境用にworking directory相対とバイナリ相対の両方を試します。
func runMigrations(dsn string, lg interface {
	Info(msg string, args ...any)
}) error {
	// 優先順位: (1) 環境変数 KESSAI_MIGRATIONS_PATH、(2) /app/db/migrations（distrolessコンテナ内）、(3) db/migrations（開発時）
	candidates := []string{"db/migrations", "/app/db/migrations"}
	if p := os.Getenv("KESSAI_MIGRATIONS_PATH"); p != "" {
		candidates = append([]string{p}, candidates...)
	}
	var lastErr error
	for _, path := range candidates {
		path = filepath.Clean(path)
		// 存在しないパスはfileソースを開く段階で失敗するので、次の候補へ進む
		m, err := migrate.New("file://"+path, migrateDSN(dsn))
		if err != nil {
			lastErr = err
			continue
		}
		if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
			return err
		}
		lg.Info("migrations applied", "path", path)
		return nil
	}
	return lastErr
}

// migrateDSN pgx形式 postgres://... はそのままgolang-migrateのpostgresドライバでも動きます
func migrateDSN(dsn string) string { return dsn }

// core 管理画面と購入画面のハンドラが共有する依存
type core struct {
	lg    *slog.Logger
	q     *sqlc.Queries
	sc    stripeclient.Client
	uc    *payment.UseCase
	store payment.Store
	br    *breaker.Breaker
}

func newAdminDeps(cfg config.Config, c core) *admin.Deps {
	return &admin.Deps{
		Logger: c.lg, Queries: c.q, Sessions: admin.NewPGSessionStore(c.q, idgen.NewDefault()),
		IDs: idgen.NewDefault(), Stripe: c.sc, UseCase: c.uc, Store: c.store,
		LoginLimiter: newLoginLimiter(),
		IPLimiter:    newLoginIPLimiter(),
		ProxyHops:    cfg.TrustedProxyHops,
		Breaker:      c.br,
		SessionTTL:   12 * time.Hour,
	}
}

func newCheckoutDeps(cfg config.Config, c core, tokusho templates.TokushoSnapshot, webhook, adminMux http.Handler) httpx.CheckoutDeps {
	return httpx.CheckoutDeps{
		Logger: c.lg, Queries: c.q, UseCase: c.uc, Stripe: c.sc, IDGen: idgen.NewDefault(),
		PubKey: cfg.StripePublishableKey, StripeMock: cfg.StripeMockURL != "", Tokusho: tokusho,
		WebhookHandler: webhook, AdminMux: adminMux,
		ProxyHops: cfg.TrustedProxyHops, CheckoutClosed: cfg.WebhookSecretPending(),
	}
}

// newAdminMux /admin 配下のルートを返します。ログイン画面以外はすべて RequireAuth を通します。
func newAdminMux(d *admin.Deps, events http.HandlerFunc) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", d.LoginForm)
	mux.HandleFunc("POST /login", d.Login)
	mux.HandleFunc("POST /logout", d.Logout)
	mux.Handle("GET /", d.RequireAuth(http.HandlerFunc(d.Dashboard)))
	mux.Handle("GET /events", d.RequireAuth(http.HandlerFunc(d.EventLog)))
	mux.Handle("GET /events/stream", d.RequireAuth(events))
	mux.Handle("GET /payments/{payment_id}", d.RequireAuth(http.HandlerFunc(d.Detail)))
	mux.Handle("POST /payments/{payment_id}/refund", d.RequireAuth(http.HandlerFunc(d.Refund)))
	mux.Handle("POST /payments/{payment_id}/capture", d.RequireAuth(http.HandlerFunc(d.Capture)))
	return mux
}

// newPublicHandler Stripeを呼ぶ公開ルートに送信元IPごとの回数制限を付けて、公開側のルーターを組み立てます
func newPublicHandler(deps httpx.CheckoutDeps, csrfKey []byte) http.Handler {
	return httpx.NewMux(withPSPLimiter(deps), csrfKey, "web/static")
}

// withPSPLimiter 公開ルートの上限は基本設計書のとおり送信元IPごとに1分30回
func withPSPLimiter(d httpx.CheckoutDeps) httpx.CheckoutDeps {
	d.PSPLimiter = admin.NewRateLimiter(time.Minute, 30)
	return d
}

// newLoginLimiter ログインのアカウント単位の上限は基本設計書のとおり15分5回
func newLoginLimiter() *admin.RateLimiter { return admin.NewRateLimiter(15*time.Minute, 5) }

// newLoginIPLimiter ログインのIP単位の上限は基本設計書のとおり15分20回
func newLoginIPLimiter() *admin.RateLimiter { return admin.NewRateLimiter(15*time.Minute, 20) }

func newStripeClient(cfg config.Config, br *breaker.Breaker) stripeclient.Client {
	if cfg.StripeMockURL == "" {
		return stripeclient.New(cfg.StripeSecretKey, br)
	}
	backends := &stripe.Backends{
		API: stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
			URL: stripe.String(cfg.StripeMockURL),
		}),
	}
	return stripeclient.NewWithBackend(cfg.StripeSecretKey, backends, br)
}
