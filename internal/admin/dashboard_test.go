package admin_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/httpx/httpxproto"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/idgen"
)

// fixedBreaker 決まった状態を返すブレーカーのスタブ。
type fixedBreaker struct{ state breaker.State }

func (b fixedBreaker) State() breaker.State { return b.state }

// insertPaymentInState 別の商品で指定状態の決済を1件足し、決済IDを返す。
func insertPaymentInState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, state string) string {
	t.Helper()
	ids := idgen.NewDefault()
	prodID, paymentID := ids.New(), ids.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO products (id, name, price_jpy, tokusho_snapshot) VALUES ($1,'デモ2',2000,'{}'::jsonb)`, prodID); err != nil {
		t.Fatalf("seed product: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO payments (id, product_id, amount_jpy, state) VALUES ($1,$2,2000,$3::payment_state)`,
		paymentID, prodID, state); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	return paymentID
}

func TestDashboard_filters_by_state_and_returns_table_fragment_for_htmx(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	captured, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	authorized := insertPaymentInState(t, ctx, pool, "authorized")

	r := httptest.NewRequest("GET", "/admin/?state=captured", nil)
	r.Header.Set("HX-Request", "true")
	rr := recordAndCall(deps.Dashboard, r)
	body := rr.Body.String()
	if rr.Code != 200 {
		t.Fatalf("status=%d body=%s", rr.Code, body)
	}
	if strings.Contains(body, "<html") {
		t.Fatalf("htmxの要求には表の部分だけを返すべき: %s", body)
	}
	if !strings.Contains(body, captured) || strings.Contains(body, authorized) {
		t.Fatalf("captured だけを含むべき: %s", body)
	}
}

func TestDashboard_ignores_unknown_state(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	captured, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	authorized := insertPaymentInState(t, ctx, pool, "authorized")

	rr := recordAndCall(deps.Dashboard, httptest.NewRequest("GET", "/admin/?state=bogus", nil))
	body := rr.Body.String()
	if rr.Code != 200 || !strings.Contains(body, captured) || !strings.Contains(body, authorized) {
		t.Fatalf("不正な状態は絞り込まずに全件を返すべき: status=%d", rr.Code)
	}
}

func TestDashboard_rows_link_to_detail_and_page_shows_breaker(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	deps.Breaker = fixedBreaker{state: breaker.StateOpen}

	rr := recordAndCall(deps.Dashboard, httptest.NewRequest("GET", "/admin/", nil))
	body := rr.Body.String()
	if !strings.Contains(body, `href="/admin/payments/`+paymentID+`"`) {
		t.Fatalf("行から詳細画面へのリンクが無い: %s", body)
	}
	if !strings.Contains(body, "Stripe呼び出し: 遮断中（open）") {
		t.Fatalf("ヘッダにブレーカー状態が無い: %s", body)
	}
}

func TestDashboard_huge_page_returns_empty_table(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)

	rr := recordAndCall(deps.Dashboard, httptest.NewRequest("GET", "/admin/?page=99999999999", nil))
	if rr.Code != 200 || strings.Contains(rr.Body.String(), paymentID) {
		t.Fatalf("範囲外のページは空の表を返すべき: status=%d", rr.Code)
	}
}

func TestLoginForm_embeds_csrf_token_from_context_then_cookie(t *testing.T) {
	var logs bytes.Buffer
	deps := &admin.Deps{Logger: slog.New(slog.NewTextHandler(&logs, nil))}

	r := httptest.NewRequest("GET", "/admin/login", nil)
	r = r.WithContext(httpxproto.WithCSRFToken(r.Context(), "token-from-context"))
	r.AddCookie(&http.Cookie{Name: httpxproto.CSRFCookieName, Value: "token-from-cookie", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	if body := recordAndCall(deps.LoginForm, r).Body.String(); !strings.Contains(body, `value="token-from-context"`) {
		t.Fatalf("Contextのトークンを優先するべき: %s", body)
	}

	r2 := httptest.NewRequest("GET", "/admin/login", nil)
	r2.AddCookie(&http.Cookie{Name: httpxproto.CSRFCookieName, Value: "token-from-cookie", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	if body := recordAndCall(deps.LoginForm, r2).Body.String(); !strings.Contains(body, `value="token-from-cookie"`) {
		t.Fatalf("Contextに無ければCookieのトークンを使うべき: %s", body)
	}
	if logs.Len() != 0 {
		t.Fatalf("正常な描画でエラーログを出してはいけない: %s", logs.String())
	}
}

func TestDashboard_pages_by_50_rows(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	first, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	for range 49 {
		insertPaymentInState(t, ctx, pool, "authorized")
	}
	page1 := recordAndCall(deps.Dashboard, httptest.NewRequest("GET", "/admin/", nil)).Body.String()
	if strings.Contains(page1, "次へ") {
		t.Fatal("ちょうど50件なら次ページは無い")
	}

	insertPaymentInState(t, ctx, pool, "authorized")
	page1 = recordAndCall(deps.Dashboard, httptest.NewRequest("GET", "/admin/", nil)).Body.String()
	if !strings.Contains(page1, `href="/admin/?page=2"`) || strings.Contains(page1, first) {
		t.Fatal("51件なら1ページ目に次へのリンクがあり、最も古い決済は載らない")
	}
	page2 := recordAndCall(deps.Dashboard, httptest.NewRequest("GET", "/admin/?page=2", nil)).Body.String()
	if !strings.Contains(page2, first) || strings.Count(page2, `href="/admin/payments/`) != 1 || !strings.Contains(page2, `href="/admin/?page=1"`) {
		t.Fatal("2ページ目には最も古い1件と前へのリンクだけが載る")
	}
}

func TestDashboard_returns_full_page_for_htmx_history_restore(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	_, deps, _, _ := setupCapturedPayment(t, ctx, pool)

	r := httptest.NewRequest("GET", "/admin/?state=captured", nil)
	r.Header.Set("HX-Request", "true")
	r.Header.Set("HX-History-Restore-Request", "true")
	if body := recordAndCall(deps.Dashboard, r).Body.String(); !strings.Contains(body, "<html") {
		t.Fatalf("履歴の復元はbody全体を差し替えるので、ページ全体を返すべき: %s", body)
	}
}

func TestDashboard_pages_rows_with_same_created_at_without_gaps(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	_, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	for range 50 {
		insertPaymentInState(t, ctx, pool, "authorized")
	}
	if _, err := pool.Exec(ctx, `UPDATE payments SET created_at = '2026-12-01T00:00:00Z'`); err != nil {
		t.Fatalf("align created_at: %v", err)
	}
	var minID string
	if err := pool.QueryRow(ctx, `SELECT min(id) FROM payments`).Scan(&minID); err != nil {
		t.Fatalf("min id: %v", err)
	}
	page1 := recordAndCall(deps.Dashboard, httptest.NewRequest("GET", "/admin/", nil)).Body.String()
	page2 := recordAndCall(deps.Dashboard, httptest.NewRequest("GET", "/admin/?page=2", nil)).Body.String()
	if strings.Contains(page1, minID) || !strings.Contains(page2, minID) {
		t.Fatal("作成日時が同じならIDの降順で並び、最小のIDは2ページ目に1回だけ載る")
	}
}
