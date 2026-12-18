package templates_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
	"github.com/okamyuji/kessai/web/templates"
)

func TestBreakerBadge_renders_label_for_each_state(t *testing.T) {
	for state, want := range map[breaker.State]string{
		breaker.StateClosed:   "正常（closed）",
		breaker.StateOpen:     "遮断中（open）",
		breaker.StateHalfOpen: "試行中（half_open）",
	} {
		var body bytes.Buffer
		if err := templates.BreakerBadge(state).Render(context.Background(), &body); err != nil {
			t.Fatalf("Render: %v", err)
		}
		if !strings.Contains(body.String(), "Stripe呼び出し: "+want) {
			t.Fatalf("state=%v body=%q want %q", state, body.String(), want)
		}
	}
}

func TestPaymentsTable_formats_amounts_jst_times_and_page_links(t *testing.T) {
	rows := []sqlc.Payment{{
		ID: "pay-1", State: sqlc.PaymentStatePartiallyRefunded, AmountJpy: 1234567, RefundedJpy: 500,
		CreatedAt: pgtype.Timestamptz{Time: time.Date(2026, 12, 1, 15, 30, 0, 0, time.UTC), Valid: true},
	}}
	view := templates.PaymentFilterView{State: "captured", FromDate: "2026-12-01", Page: 2, HasNext: true}
	var body bytes.Buffer
	if err := templates.PaymentsTable(rows, view).Render(context.Background(), &body); err != nil {
		t.Fatalf("Render: %v", err)
	}
	html := body.String()
	for _, want := range []string{
		"1,234,567円", "500円", "2026-12-02 00:30:00",
		`href="/admin/?from=2026-12-01&amp;page=1&amp;state=captured"`,
		`href="/admin/?from=2026-12-01&amp;page=3&amp;state=captured"`,
		`hx-get="/admin/?from=2026-12-01&amp;page=1&amp;state=captured"`,
		`hx-get="/admin/?from=2026-12-01&amp;page=3&amp;state=captured"`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("%q が無い: %s", want, html)
		}
	}
}

func TestPaymentsTable_hides_page_links_on_single_page(t *testing.T) {
	var body bytes.Buffer
	if err := templates.PaymentsTable(nil, templates.PaymentFilterView{Page: 1}).Render(context.Background(), &body); err != nil {
		t.Fatalf("Render: %v", err)
	}
	html := body.String()
	if strings.Contains(html, "前へ") || strings.Contains(html, "次へ") || !strings.Contains(html, "該当する決済はありません") {
		t.Fatalf("1ページだけならページ送りを出さず、空の旨を出す: %s", html)
	}
}
