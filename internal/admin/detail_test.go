package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/money"
)

// seedDetailRecords 決済に遷移履歴・台帳・Webhook・Outbox・監査ログを1件ずつ付ける。
func seedDetailRecords(t *testing.T, ctx context.Context, pool *pgxpool.Pool, paymentID, pi string) (webhookStripeID string) {
	t.Helper()
	ids := idgen.NewDefault()
	whID := ids.New()
	webhookStripeID = "evt_detail_" + whID
	payload, _ := json.Marshal(map[string]any{"data": map[string]any{"object": map[string]any{"id": pi}}})
	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO payment_transitions (id, payment_id, from_state, to_state, event, actor) VALUES ($1,$2,'authorized','captured','Capture','admin-detail')`,
			[]any{ids.New(), paymentID}},
		{`INSERT INTO ledger_entries (id, transfer_id, account, side, amount_jpy, payment_id) VALUES ($1,'tr-detail','psp_receivable','debit',1000,$2)`,
			[]any{ids.New(), paymentID}},
		{`INSERT INTO webhook_events (id, stripe_event_id, event_type, payload, status) VALUES ($1,$2,'payment_intent.succeeded',$3,'processed')`,
			[]any{whID, webhookStripeID, payload}},
		{`INSERT INTO outbox_events (id, event_type, payload, status, retry_count, last_error) VALUES ($1,'payment_intent.succeeded',$2,'failed',6,'stripe timeout')`,
			[]any{ids.New(), `{"webhook_event_id":"` + whID + `"}`}},
		{`INSERT INTO audit_logs (id, actor, action, subject_type, subject_id, detail) VALUES ($1,'admin-detail','capture','payment',$2,'{}'::jsonb)`,
			[]any{ids.New(), paymentID}},
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql[:30], err)
		}
	}
	return webhookStripeID
}

func detailRequest(paymentID string) *http.Request {
	r := httptest.NewRequest("GET", "/admin/payments/"+paymentID, nil)
	r.SetPathValue("payment_id", paymentID)
	return r
}

func TestDetail_shows_summary_transitions_ledger_events_and_audit_logs(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	stripeEventID := seedDetailRecords(t, ctx, pool, paymentID, "pi_test")

	rr := recordAndCall(deps.Detail, detailRequest(paymentID))
	body := rr.Body.String()
	if rr.Code != 200 {
		t.Fatalf("status=%d body=%s", rr.Code, body)
	}
	for _, want := range []string{
		paymentID, "1,000円", "状態遷移", "authorized → captured", "台帳", "psp_receivable",
		"関連イベント", stripeEventID, "処理済み", "失敗", "stripe timeout", "監査ログ", "admin-detail",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("%q が無い: %s", want, body)
		}
	}
}

func TestDetail_returns_problem_for_unknown_payment(t *testing.T) {
	pool := requirePG(t)
	_, deps, _, _ := setupCapturedPayment(t, context.Background(), pool)

	rr := recordAndCall(deps.Detail, detailRequest("01NOTEXIST0000000000000000"))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "決済が見つからない") {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestDetail_shows_actions_only_in_allowed_states(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		state           string
		refund, capture bool
	}{
		{"captured", true, false},
		{"partially_refunded", true, false},
		{"authorized", false, true},
		{"refunded", false, false},
	} {
		t.Run(tc.state, func(t *testing.T) {
			paymentID, deps, _, _ := setupPaymentInState(t, ctx, requirePG(t), tc.state)
			body := recordAndCall(deps.Detail, detailRequest(paymentID)).Body.String()
			if got := strings.Contains(body, `id="refund-form"`); got != tc.refund {
				t.Fatalf("返金フォームの有無=%v want %v", got, tc.refund)
			}
			if got := strings.Contains(body, `id="capture-form"`); got != tc.capture {
				t.Fatalf("キャプチャボタンの有無=%v want %v", got, tc.capture)
			}
		})
	}
}

func htmxPOST(t *testing.T, target, body, paymentID string) *http.Request {
	t.Helper()
	r := newPOST(t, target, body)
	r.SetPathValue("payment_id", paymentID)
	r.Header.Set("HX-Request", "true")
	return r
}

func TestRefund_htmx_success_returns_204_with_HX_Refresh(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, _ := setupCapturedPayment(t, context.Background(), pool)
	rr := recordAndCall(deps.Refund, htmxPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=300&refunded_jpy=0&reason=test", paymentID))
	if rr.Code != http.StatusNoContent || rr.Header().Get("HX-Refresh") != "true" {
		t.Fatalf("status=%d HX-Refresh=%q body=%s", rr.Code, rr.Header().Get("HX-Refresh"), rr.Body.String())
	}
}

func TestRefund_htmx_over_remaining_returns_problem_without_HX_Refresh(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, _ := setupCapturedPayment(t, context.Background(), pool)
	rr := recordAndCall(deps.Refund, htmxPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=1001&refunded_jpy=0", paymentID))
	if rr.Code != http.StatusUnprocessableEntity || rr.Header().Get("HX-Refresh") != "" {
		t.Fatalf("status=%d HX-Refresh=%q", rr.Code, rr.Header().Get("HX-Refresh"))
	}
	if !strings.Contains(rr.Body.String(), "/problems/refund-exceeds-amount") || !strings.Contains(rr.Body.String(), `"detail":"返金額が残額を超える"`) {
		t.Fatalf("body=%s", rr.Body.String())
	}
}

func TestCapture_htmx_success_returns_204_with_HX_Refresh(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, _ := setupPaymentInState(t, context.Background(), pool, "authorized")
	rr := recordAndCall(deps.Capture, htmxPOST(t, "/admin/payments/"+paymentID+"/capture", "", paymentID))
	if rr.Code != http.StatusNoContent || rr.Header().Get("HX-Refresh") != "true" {
		t.Fatalf("status=%d HX-Refresh=%q body=%s", rr.Code, rr.Header().Get("HX-Refresh"), rr.Body.String())
	}
}

func TestCapture_htmx_non_authorized_returns_problem(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, _ := setupCapturedPayment(t, context.Background(), pool)
	rr := recordAndCall(deps.Capture, htmxPOST(t, "/admin/payments/"+paymentID+"/capture", "", paymentID))
	if rr.Code != http.StatusConflict || rr.Header().Get("HX-Refresh") != "" {
		t.Fatalf("status=%d HX-Refresh=%q", rr.Code, rr.Header().Get("HX-Refresh"))
	}
	if !strings.Contains(rr.Body.String(), `"detail":"この状態の決済はキャプチャできない"`) {
		t.Fatalf("body=%s", rr.Body.String())
	}
}

func TestRefund_htmx_psp_unavailable_returns_503_without_internal_prefix(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, stripe := setupCapturedPayment(t, context.Background(), pool)
	stripe.err = stripeclient.ErrPSPUnavailable
	rr := recordAndCall(deps.Refund, htmxPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=100&refunded_jpy=0", paymentID))
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), `"detail":"決済代行が一時的に利用できない。時間を置いて再試行する"`) {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestRefund_form_without_htmx_still_returns_json(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, _ := setupCapturedPayment(t, context.Background(), pool)
	r := newPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=300&refunded_jpy=0")
	r.SetPathValue("payment_id", paymentID)
	rr := recordAndCall(deps.Refund, r)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"refunded_jpy":300`) {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestDetail_shows_refund_webhooks_and_refund_attempts_with_stripe_status(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.createStatus = "pending"
	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "顧客の依頼", "admin-1")
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"data": map[string]any{"object": map[string]any{"id": res.StripeRef, "payment_intent": "pi_test"}}})
	if _, err := pool.Exec(ctx, `INSERT INTO webhook_events (id, stripe_event_id, event_type, payload, status) VALUES ($1,'evt_refund_detail','refund.updated',$2,'processed')`,
		idgen.NewDefault().New(), payload); err != nil {
		t.Fatal(err)
	}

	body := recordAndCall(deps.Detail, detailRequest(paymentID)).Body.String()

	for _, want := range []string{"evt_refund_detail", "refund.updated", "返金の試行", "Stripeで処理中", "pending", "顧客の依頼", "300円"} {
		if !strings.Contains(body, want) {
			t.Fatalf("%q が無い: %s", want, body)
		}
	}
}
