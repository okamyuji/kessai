package admin_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/idgen"
)

func TestEventLog_htmx_returns_panel_with_breaker_and_both_tables(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	_, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	deps.Breaker = fixedBreaker{state: breaker.StateOpen}
	ids := idgen.NewDefault()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO webhook_events (id, stripe_event_id, event_type, payload, status) VALUES ($1,'evt_log_received','payment_intent.succeeded','{}'::jsonb,'received')`, []any{ids.New()}},
		{`INSERT INTO outbox_events (id, event_type, payload, status, retry_count, next_attempt_at, last_error) VALUES ($1,'retrying.event','{}'::jsonb,'pending',2,'2026-12-01T00:05:00Z','boom')`, []any{ids.New()}},
		{`INSERT INTO outbox_events (id, event_type, payload, status, retry_count, last_error) VALUES ($1,'dead.event','{}'::jsonb,'failed',6,'stripe timeout')`, []any{ids.New()}},
	} {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	r := httptest.NewRequest("GET", "/admin/events", nil)
	r.Header.Set("HX-Request", "true")
	rr := recordAndCall(deps.EventLog, r)
	body := rr.Body.String()
	if rr.Code != 200 || strings.Contains(body, "<html") {
		t.Fatalf("htmxにはパネルだけを返すべき: status=%d body=%s", rr.Code, body)
	}
	for _, want := range []string{
		`id="breaker-badge" hx-swap-oob="true"`, "Stripe呼び出し: 遮断中（open）",
		"evt_log_received", "受信済み",
		"retrying.event", "リトライ待ち", "（次回 2026-12-01 09:05:00）",
		"dead.event", "失敗", "（stripe timeout）",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("%q が無い: %s", want, body)
		}
	}
}

func TestEventLog_full_page_refreshes_on_sse_notifications(t *testing.T) {
	pool := requirePG(t)
	_, deps, _, _ := setupCapturedPayment(t, context.Background(), pool)

	body := recordAndCall(deps.EventLog, httptest.NewRequest("GET", "/admin/events", nil)).Body.String()
	for _, want := range []string{
		"<html", `src="/static/admin-events.js"`,
		`hx-get="/admin/events"`, `hx-trigger="kessai:refresh from:body"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("%q が無い: %s", want, body)
		}
	}
	if strings.Contains(body, `hx-swap-oob`) {
		t.Fatal("ページ全体の描画ではヘッダのブレーカー表示を重ねて出さない")
	}
}
