package outboxhandler_test

import (
	"context"
	"encoding/json"
	"errors"
	stripe "github.com/stripe/stripe-go/v87"
	"io"
	"log"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/ledger"
	"github.com/okamyuji/kessai/internal/outbox"
	"github.com/okamyuji/kessai/internal/payment"
	"github.com/okamyuji/kessai/internal/payment/outboxhandler"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
	"github.com/okamyuji/kessai/internal/testsupport/pgcontainer"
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

type stubStripe struct{}

func (*stubStripe) CreatePaymentIntent(context.Context, stripeclient.CreateIntentRequest) (*stripeclient.Intent, error) {
	return &stripeclient.Intent{ID: "pi_x", ClientSecret: "cs_x", Status: "requires_confirmation"}, nil
}
func (*stubStripe) RetrievePaymentIntent(context.Context, string) (*stripeclient.Intent, error) {
	return nil, nil
}
func (*stubStripe) CapturePaymentIntent(context.Context, stripeclient.CaptureRequest) (*stripeclient.Intent, error) {
	return nil, nil
}
func (*stubStripe) ListRefunds(context.Context, string) ([]stripeclient.Refund, error) {
	return nil, nil
}
func (*stubStripe) GetRefund(context.Context, string) (*stripeclient.Refund, error) {
	return nil, nil
}

func (*stubStripe) Refund(context.Context, stripeclient.RefundRequest) (*stripeclient.Refund, error) {
	return nil, nil
}

// payment_intent.succeeded を受け取ると、payments.stateはcapturedになり、
// ledger_entriesに借方=PSP未収金/貸方=売上 の1組が追記される。
// 未対応イベント種別は成功扱いで無視されること
func TestOutboxHandler_UnknownEvent_Skipped(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	store := payment.NewPGStore(pool, q)
	uc := payment.NewUseCase(store, &stubStripe{}, idgen.NewDefault(), "manual", time.Hour)
	prodID, paymentID, pi := seedProductPayment(t, ctx, pool, 500)
	_ = prodID
	// 未対応イベント種別
	whID := idgen.NewDefault().New()
	stripeEventID := "evt_unknown_" + paymentID
	stripePayload, _ := json.Marshal(map[string]any{
		"id": stripeEventID, "type": "charge.dispute.created",
		"data": map[string]any{"object": map[string]any{"id": pi, "amount": float64(500)}},
	})
	if _, err := q.TryInsertWebhookEvent(ctx, sqlc.TryInsertWebhookEventParams{
		ID: whID, StripeEventID: stripeEventID, EventType: "charge.dispute.created", Payload: stripePayload,
	}); err != nil {
		t.Fatalf("wh: %v", err)
	}
	obxPayload, _ := json.Marshal(map[string]string{"webhook_event_id": whID, "stripe_event_id": stripeEventID})
	if _, err := q.EnqueueOutboxEvent(ctx, sqlc.EnqueueOutboxEventParams{
		ID: idgen.NewDefault().New(), EventType: "charge.dispute.created", Payload: obxPayload,
	}); err != nil {
		t.Fatalf("enq: %v", err)
	}
	handler := outboxhandler.New(q, uc, store, idgen.NewDefault(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	relay := outbox.New(pool, q, handler.Handle, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if n, err := relay.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("RunOnce n=%d err=%v", n, err)
	}
	// state 変更なし
	p, _ := q.GetPayment(ctx, paymentID)
	if string(p.State) != "created" {
		t.Fatalf("state=%s want created", p.State)
	}
}

// payment_intent.payment_failed でfailed遷移
func TestOutboxHandler_PaymentFailed_Transitions(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	store := payment.NewPGStore(pool, q)
	uc := payment.NewUseCase(store, &stubStripe{}, idgen.NewDefault(), "manual", time.Hour)
	prodID, paymentID, pi := seedProductPayment(t, ctx, pool, 500)
	_ = prodID
	whID := idgen.NewDefault().New()
	stripeEventID := "evt_fail_" + paymentID
	stripePayload, _ := json.Marshal(map[string]any{
		"id": stripeEventID, "type": "payment_intent.payment_failed",
		"data": map[string]any{"object": map[string]any{"id": pi, "amount": float64(500)}},
	})
	if _, err := q.TryInsertWebhookEvent(ctx, sqlc.TryInsertWebhookEventParams{
		ID: whID, StripeEventID: stripeEventID, EventType: "payment_intent.payment_failed", Payload: stripePayload,
	}); err != nil {
		t.Fatalf("wh: %v", err)
	}
	obxPayload, _ := json.Marshal(map[string]string{"webhook_event_id": whID, "stripe_event_id": stripeEventID})
	if _, err := q.EnqueueOutboxEvent(ctx, sqlc.EnqueueOutboxEventParams{
		ID: idgen.NewDefault().New(), EventType: "payment_intent.payment_failed", Payload: obxPayload,
	}); err != nil {
		t.Fatalf("enq: %v", err)
	}
	handler := outboxhandler.New(q, uc, store, idgen.NewDefault(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	relay := outbox.New(pool, q, handler.Handle, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := relay.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	p, _ := q.GetPayment(ctx, paymentID)
	if string(p.State) != "failed" {
		t.Fatalf("state=%s want failed", p.State)
	}
}

func TestOutboxHandler_PaymentIntentSucceeded_TransitionAndLedger(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	store := payment.NewPGStore(pool, q)
	uc := payment.NewUseCase(store, &stubStripe{}, idgen.NewDefault(), "manual", time.Hour)

	prodID, paymentID, pi := seedProductPayment(t, ctx, pool, 1000)
	whID, stripeEventID := insertWebhook(t, ctx, q, pi)
	enqueueOutbox(t, ctx, q, whID, stripeEventID)
	_ = prodID // 参照維持

	handler := outboxhandler.New(q, uc, store, idgen.NewDefault(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	relay := outbox.New(pool, q, handler.Handle, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if n, err := relay.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("RunOnce n=%d err=%v", n, err)
	}
	assertCapturedWithLedger(t, ctx, q, paymentID)

	// Outboxリトライで同一transfer_idの再挿入がON CONFLICTでスキップされることを再実行で確認
	enqueueOutbox(t, ctx, q, whID, stripeEventID)
	if _, err := relay.RunOnce(ctx); err != nil {
		t.Fatalf("再run: %v", err)
	}
	les2, _ := q.ListLedgerByPayment(ctx, paymentID)
	if len(les2) != 2 {
		t.Fatalf("再run後もledgerは2件のはず: got %d", len(les2))
	}
}

// 管理画面のキャプチャがStripeで成功した後にDBへの記録が失われると、決済はauthorizedのまま残る。
// Stripeが送るpayment_intent.succeededで、キャプチャの遷移と台帳が記録されることを検証する
func TestOutboxHandler_PaymentIntentSucceeded_RecordsCaptureLostAfterAdminCapture(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	store := payment.NewPGStore(pool, q)
	uc := payment.NewUseCase(store, &stubStripe{}, idgen.NewDefault(), "manual", time.Hour)
	_, paymentID, pi := seedProductPayment(t, ctx, pool, 1000)
	if _, err := pool.Exec(ctx, `UPDATE payments SET state = 'authorized' WHERE id = $1`, paymentID); err != nil {
		t.Fatalf("authorized: %v", err)
	}
	whID, stripeEventID := insertWebhook(t, ctx, q, pi)
	enqueueOutbox(t, ctx, q, whID, stripeEventID)
	handler := outboxhandler.New(q, uc, store, idgen.NewDefault(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	relay := outbox.New(pool, q, handler.Handle, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if n, err := relay.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("RunOnce n=%d err=%v", n, err)
	}

	assertCapturedWithLedger(t, ctx, q, paymentID)
}

func TestHandle_marks_webhook_event_processed_on_success(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	store := payment.NewPGStore(pool, q)
	uc := payment.NewUseCase(store, &stubStripe{}, idgen.NewDefault(), "manual", time.Hour)
	_, _, pi := seedProductPayment(t, ctx, pool, 1000)
	whID, stripeEventID := insertWebhook(t, ctx, q, pi)
	enqueueOutbox(t, ctx, q, whID, stripeEventID)

	handler := outboxhandler.New(q, uc, store, idgen.NewDefault(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	relay := outbox.New(pool, q, handler.Handle, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if n, err := relay.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("RunOnce n=%d err=%v", n, err)
	}
	assertWebhookProcessed(t, ctx, pool, whID)
}

// -- ヘルパ ----------------------------------------------------------------

func seedProductPayment(t *testing.T, ctx context.Context, pool *pgxpool.Pool, amountJPY int64) (string, string, string) {
	t.Helper()
	ids := idgen.NewDefault()
	prodID := ids.New()
	paymentID := ids.New()
	pi := "pi_ok_" + paymentID
	if _, err := pool.Exec(ctx,
		`INSERT INTO products (id, name, price_jpy, tokusho_snapshot) VALUES ($1,$2,$3,$4::jsonb)`,
		prodID, "demo", amountJPY, `{}`); err != nil {
		t.Fatalf("seed product: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO payments (id, product_id, amount_jpy, stripe_payment_intent_id) VALUES ($1,$2,$3,$4)`,
		paymentID, prodID, amountJPY, pi); err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	return prodID, paymentID, pi
}

func insertWebhook(t *testing.T, ctx context.Context, q *sqlc.Queries, pi string) (string, string) {
	t.Helper()
	whID := idgen.NewDefault().New()
	stripeEventID := "evt_" + pi
	stripePayload, _ := json.Marshal(map[string]any{
		"id": stripeEventID, "type": "payment_intent.succeeded",
		"data": map[string]any{"object": map[string]any{"id": pi, "amount": float64(1000)}},
	})
	if _, err := q.TryInsertWebhookEvent(ctx, sqlc.TryInsertWebhookEventParams{
		ID: whID, StripeEventID: stripeEventID, EventType: "payment_intent.succeeded",
		Payload: stripePayload,
	}); err != nil {
		t.Fatalf("insert webhook: %v", err)
	}
	return whID, stripeEventID
}

func enqueueOutbox(t *testing.T, ctx context.Context, q *sqlc.Queries, whID, stripeEventID string) {
	t.Helper()
	enqueueOutboxType(t, ctx, q, whID, stripeEventID, "payment_intent.succeeded")
}

func enqueueOutboxType(t *testing.T, ctx context.Context, q *sqlc.Queries, whID, stripeEventID, eventType string) {
	t.Helper()
	obxPayload, _ := json.Marshal(map[string]string{
		"webhook_event_id": whID, "stripe_event_id": stripeEventID,
	})
	if _, err := q.EnqueueOutboxEvent(ctx, sqlc.EnqueueOutboxEventParams{
		ID: idgen.NewDefault().New(), EventType: eventType, Payload: obxPayload,
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
}

func assertCapturedWithLedger(t *testing.T, ctx context.Context, q *sqlc.Queries, paymentID string) {
	t.Helper()
	p, err := q.GetPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(p.State) != "captured" {
		t.Fatalf("state=%s want captured", p.State)
	}
	les, err := q.ListLedgerByPayment(ctx, paymentID)
	if err != nil || len(les) != 2 {
		t.Fatalf("ledger len=%d err=%v", len(les), err)
	}
	var debitAcct, creditAcct ledger.Account
	for _, l := range les {
		if l.Side == "debit" {
			debitAcct = ledger.Account(l.Account)
		} else {
			creditAcct = ledger.Account(l.Account)
		}
	}
	if debitAcct != ledger.AccountPSPReceivable || creditAcct != ledger.AccountSales {
		t.Fatalf("勘定不一致 debit=%s credit=%s", debitAcct, creditAcct)
	}
}

func assertWebhookProcessed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, whID string) {
	t.Helper()
	var status string
	var processedAtSet bool
	if err := pool.QueryRow(ctx,
		`SELECT status::text, processed_at IS NOT NULL FROM webhook_events WHERE id = $1`, whID,
	).Scan(&status, &processedAtSet); err != nil {
		t.Fatalf("webhook status: %v", err)
	}
	if status != "processed" || !processedAtSet {
		t.Fatalf("webhook status=%s processed_at set=%v want processed/true", status, processedAtSet)
	}
}

// recordingSyncer 読んだ返金IDと反映した返金を記録する。読むときにOutboxの行がロックされていないかも調べる
type recordingSyncer struct {
	pool          *pgxpool.Pool
	fetched       []string
	applied       []string
	fetchErr      error
	lockedOnFetch bool
	noRefund      bool
}

func (r *recordingSyncer) FetchRefund(ctx context.Context, id string) (any, error) {
	r.fetched = append(r.fetched, id)
	if r.pool != nil {
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT id FROM outbox_events FOR UPDATE NOWAIT`); err != nil {
			r.lockedOnFetch = true
		}
	}
	if r.fetchErr != nil {
		return nil, r.fetchErr
	}
	if r.noRefund {
		return nil, nil
	}
	return &stripeclient.Refund{ID: id, Status: "failed"}, nil
}

func (r *recordingSyncer) ApplyPrepared(_ context.Context, _ payment.TxStore, prepared any) error {
	rf, ok := prepared.(*stripeclient.Refund)
	if !ok || rf == nil {
		return errors.New("返金を読んでいない")
	}
	r.applied = append(r.applied, rf.ID)
	return nil
}

func runRefundEvent(t *testing.T, eventType string, syncer *recordingSyncer) (*pgxpool.Pool, string, error) {
	t.Helper()
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	store := payment.NewPGStore(pool, q)
	uc := payment.NewUseCase(store, &stubStripe{}, idgen.NewDefault(), "manual", time.Hour)
	whID := idgen.NewDefault().New()
	stripeEventID := "evt_" + whID
	stripePayload, _ := json.Marshal(map[string]any{
		"id": stripeEventID, "type": eventType,
		"data": map[string]any{"object": map[string]any{"id": "re_" + whID, "object": "refund", "status": "failed"}},
	})
	if _, err := q.TryInsertWebhookEvent(ctx, sqlc.TryInsertWebhookEventParams{
		ID: whID, StripeEventID: stripeEventID, EventType: eventType, Payload: stripePayload,
	}); err != nil {
		t.Fatalf("wh: %v", err)
	}
	enqueueOutboxType(t, ctx, q, whID, stripeEventID, eventType)
	handler := outboxhandler.New(q, uc, store, idgen.NewDefault(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if syncer != nil {
		syncer.pool = pool
		handler.Refunds = syncer
	}
	relay := outbox.New(pool, q, handler.Handle, slog.New(slog.NewTextHandler(io.Discard, nil)))
	relay.Prepare = handler.Prepare
	_, err := relay.RunOnce(ctx)
	return pool, whID, err
}

func TestHandle_reads_refund_from_stripe_before_locking_outbox_then_applies_it(t *testing.T) {
	for _, typ := range []string{"refund.created", "refund.updated", "refund.failed"} {
		t.Run(typ, func(t *testing.T) {
			syncer := &recordingSyncer{}

			pool, whID, err := runRefundEvent(t, typ, syncer)

			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			want := "re_" + whID
			if len(syncer.fetched) != 1 || syncer.fetched[0] != want || len(syncer.applied) != 1 || syncer.applied[0] != want {
				t.Fatalf("読んだ=%v 反映した=%v want [%s]", syncer.fetched, syncer.applied, want)
			}
			if syncer.lockedOnFetch {
				t.Fatal("Stripeを読む間にOutboxの行がロックされていた")
			}
			assertWebhookProcessed(t, context.Background(), pool, whID)
		})
	}
}

func TestHandle_does_not_read_stripe_for_payment_intent_events_in_prepare(t *testing.T) {
	syncer := &recordingSyncer{}
	_, _, _ = runRefundEvent(t, "payment_intent.canceled", syncer)
	if len(syncer.fetched) != 0 {
		t.Fatalf("返金でないイベントでStripeを読んだ: %v", syncer.fetched)
	}
}

func TestHandle_keeps_refund_event_for_retry_when_read_fails_or_syncer_is_unset(t *testing.T) {
	for name, syncer := range map[string]*recordingSyncer{
		"読み込みに失敗":   {fetchErr: errors.New("stripe down")},
		"反映先なし":     nil,
		"返金が返らなかった": {noRefund: true},
	} {
		t.Run(name, func(t *testing.T) {
			pool, whID, _ := runRefundEvent(t, "refund.failed", syncer)
			assertWebhookNotProcessed(t, pool, whID)
			if syncer != nil && len(syncer.applied) != 0 {
				t.Fatalf("読めなかった返金を反映した: %v", syncer.applied)
			}
		})
	}
}

func TestHandle_does_not_count_transient_stripe_read_failure_toward_giving_up(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		wantRetry int32
	}{
		"ブレーカーがOpen": {stripeclient.ErrPSPUnavailable, 0},
		"通信の失敗":      {errors.New("connection reset by peer"), 0},
		"APIキーの誤り":   {&stripe.Error{HTTPStatusCode: 401}, 0},
		"権限の不足":      {&stripe.Error{HTTPStatusCode: 403}, 0},
		"Stripeが拒否":  {&stripe.Error{HTTPStatusCode: 404}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			pool, whID, _ := runRefundEvent(t, "refund.failed", &recordingSyncer{fetchErr: tc.err})

			var retry int32
			if err := pool.QueryRow(context.Background(),
				`SELECT retry_count FROM outbox_events WHERE payload->>'webhook_event_id' = $1`, whID).Scan(&retry); err != nil {
				t.Fatal(err)
			}
			if retry != tc.wantRetry {
				t.Fatalf("retry_count=%d want %d", retry, tc.wantRetry)
			}
		})
	}
}

func assertWebhookNotProcessed(t *testing.T, pool *pgxpool.Pool, whID string) {
	t.Helper()

	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status::text FROM webhook_events WHERE id = $1`, whID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == "processed" {
		t.Fatal("反映に失敗したのに処理済みにした")
	}
}
