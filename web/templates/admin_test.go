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

func TestOutboxStatusLabel_maps_each_status(t *testing.T) {
	for _, tc := range []struct {
		status sqlc.OutboxStatus
		retry  int32
		want   string
	}{
		{sqlc.OutboxStatusPending, 0, "未処理"},
		{sqlc.OutboxStatusPending, 1, "リトライ待ち"},
		{sqlc.OutboxStatusProcessing, 0, "処理中"},
		{sqlc.OutboxStatusDone, 0, "処理済み"},
		{sqlc.OutboxStatusFailed, 6, "失敗"},
		{sqlc.OutboxStatus("unknown"), 0, "unknown"},
	} {
		if got := templates.OutboxStatusLabel(tc.status, tc.retry); got != tc.want {
			t.Fatalf("status=%s retry=%d got %q want %q", tc.status, tc.retry, got, tc.want)
		}
	}
}

func TestWebhookStatusLabel_maps_each_status(t *testing.T) {
	for status, want := range map[sqlc.WebhookStatus]string{
		sqlc.WebhookStatusReceived:  "受信済み",
		sqlc.WebhookStatusProcessed: "処理済み",
		sqlc.WebhookStatusFailed:    "失敗",
		"unknown":                   "unknown",
	} {
		if got := templates.WebhookStatusLabel(status); got != want {
			t.Fatalf("status=%s got %q want %q", status, got, want)
		}
	}
}

func renderDetail(t *testing.T, d templates.PaymentDetail) string {
	t.Helper()
	var body bytes.Buffer
	if err := templates.PaymentDetailPage(breaker.StateClosed, "csrf-token", d).Render(context.Background(), &body); err != nil {
		t.Fatalf("Render: %v", err)
	}
	return body.String()
}

func TestPaymentDetailPage_shows_actions_by_state_and_limits_refund_to_remaining(t *testing.T) {
	for _, tc := range []struct {
		state           sqlc.PaymentState
		refund, capture bool
	}{
		{sqlc.PaymentStateCaptured, true, false},
		{sqlc.PaymentStatePartiallyRefunded, true, false},
		{sqlc.PaymentStateAuthorized, false, true},
		{sqlc.PaymentStateRefunded, false, false},
	} {
		html := renderDetail(t, templates.PaymentDetail{Payment: sqlc.Payment{ID: "pay-1", State: tc.state, AmountJpy: 1000, RefundedJpy: 300}})
		if got := strings.Contains(html, `id="refund-form"`); got != tc.refund {
			t.Fatalf("state=%s 返金フォーム=%v want %v", tc.state, got, tc.refund)
		}
		if got := strings.Contains(html, `id="capture-form"`); got != tc.capture {
			t.Fatalf("state=%s キャプチャ=%v want %v", tc.state, got, tc.capture)
		}
		if tc.refund && !strings.Contains(html, `max="700"`) {
			t.Fatalf("返金額の上限は残額700円であるべき: %s", html)
		}
	}
}

func TestPaymentDetailPage_adds_next_attempt_or_last_error_to_outbox_status(t *testing.T) {
	at := func(min int) pgtype.Timestamptz {
		return pgtype.Timestamptz{Time: time.Date(2026, 12, 1, 0, min, 0, 0, time.UTC), Valid: true}
	}
	freshErr, deadErr := "fresh error", "dead error"
	html := renderDetail(t, templates.PaymentDetail{
		Payment: sqlc.Payment{ID: "pay-1", State: sqlc.PaymentStateCaptured, AmountJpy: 1000},
		Outbox: []sqlc.OutboxEvent{
			{EventType: "retrying", Status: sqlc.OutboxStatusPending, RetryCount: 2, NextAttemptAt: at(5)},
			{EventType: "fresh", Status: sqlc.OutboxStatusPending, RetryCount: 0, NextAttemptAt: at(6), LastError: &freshErr},
			{EventType: "dead", Status: sqlc.OutboxStatusFailed, RetryCount: 6, NextAttemptAt: at(7), LastError: &deadErr},
			{EventType: "dead-noerr", Status: sqlc.OutboxStatusFailed, RetryCount: 6},
		},
	})
	for want, shown := range map[string]bool{
		"（次回 2026-12-01 09:05:00）": true,
		"（次回 2026-12-01 09:06:00）": false,
		"（次回 2026-12-01 09:07:00）": false,
		"（dead error）":             true,
		"（fresh error）":            false,
	} {
		if strings.Contains(html, want) != shown {
			t.Fatalf("%q の表示=%v want %v: %s", want, !shown, shown, html)
		}
	}
}

func TestPaymentDetailPage_disables_execute_button_while_request_is_in_flight(t *testing.T) {
	for _, state := range []sqlc.PaymentState{sqlc.PaymentStateCaptured, sqlc.PaymentStateAuthorized} {
		html := renderDetail(t, templates.PaymentDetail{Payment: sqlc.Payment{ID: "pay-1", State: state, AmountJpy: 1000}})
		if !strings.Contains(html, `hx-disabled-elt="find button[type=submit]"`) {
			t.Fatalf("state=%s 送信中は実行ボタンを押せなくするべき（二重返金を防ぐ）: %s", state, html)
		}
	}
}
