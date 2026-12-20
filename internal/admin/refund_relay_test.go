package admin_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/okamyuji/kessai/internal/outbox"
	"github.com/okamyuji/kessai/internal/payment"
	"github.com/okamyuji/kessai/internal/payment/outboxhandler"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// storeEvent Webhookを受信したことにしてOutboxへ積む
func storeEvent(t *testing.T, q *sqlc.Queries, eventType string, object map[string]any) {
	t.Helper()
	ctx := context.Background()
	whID := idgen.NewDefault().New()
	evtID := "evt_" + whID
	body, _ := json.Marshal(map[string]any{"id": evtID, "type": eventType, "data": map[string]any{"object": object}})
	if _, err := q.TryInsertWebhookEvent(ctx, sqlc.TryInsertWebhookEventParams{ID: whID, StripeEventID: evtID, EventType: eventType, Payload: body}); err != nil {
		t.Fatalf("webhook: %v", err)
	}
	meta, _ := json.Marshal(map[string]string{"webhook_event_id": whID, "stripe_event_id": evtID})
	if _, err := q.EnqueueOutboxEvent(ctx, sqlc.EnqueueOutboxEventParams{ID: idgen.NewDefault().New(), EventType: eventType, Payload: meta}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
}

func TestRelay_settles_refund_event_in_same_batch_as_payment_event_of_that_payment(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, uc, s := setupCapturedPayment(t, ctx, pool)
	s.createStatus = "pending"
	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")
	if err != nil {
		t.Fatalf("ExecuteRefund: %v", err)
	}
	s.setStatus(res.StripeRef, "succeeded")
	q := sqlc.New(pool)
	storeEvent(t, q, "payment_intent.succeeded", map[string]any{"id": "pi_test", "object": "payment_intent", "amount": 1000})
	storeEvent(t, q, "refund.updated", map[string]any{"id": res.StripeRef, "object": "refund"})
	handler := outboxhandler.New(q, uc, payment.NewPGStore(pool, q), idgen.NewDefault(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	handler.Refunds = deps
	relay := outbox.New(pool, q, handler.Handle, slog.New(slog.NewTextHandler(io.Discard, nil)))
	relay.Prepare = handler.Prepare
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	_, err = relay.RunOnce(runCtx)

	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	assertRefundLedger(t, pool, paymentID, 1, 0, "partially_refunded", 300)
	var pending int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE status <> 'done'`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("残ったイベント=%d err=%v", pending, err)
	}
}
