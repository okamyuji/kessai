package outbox_test

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/outbox"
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

func enqueue(t *testing.T, ctx context.Context, q *sqlc.Queries, eventType string) string {
	t.Helper()
	ids := idgen.NewDefault()
	id := ids.New()
	if _, err := q.EnqueueOutboxEvent(ctx, sqlc.EnqueueOutboxEventParams{
		ID: id, EventType: eventType, Payload: []byte(`{}`),
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return id
}

func TestRelay_RunOnce_HappyPath_MarksDone(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	enqueue(t, ctx, q, "test.ok")
	enqueue(t, ctx, q, "test.ok")

	handler := func(_ context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error { return nil }
	r := outbox.New(pool, q, handler, slog.New(slog.NewTextHandler(io.Discard, nil)))
	n, err := r.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if n != 2 {
		t.Fatalf("processed=%d want 2", n)
	}
	// 全部doneになっていて、pendingは残らない
	rows, err := q.ListOutboxEvents(ctx, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, r := range rows {
		if r.Status != sqlc.OutboxStatusDone {
			t.Fatalf("status=%s want done: %+v", r.Status, r)
		}
	}
}

func TestRelay_HandlerFails_Reschedules(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	id := enqueue(t, ctx, q, "test.fail")

	fixedNow := time.Now()
	handler := func(_ context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error {
		return errors.New("boom")
	}
	r := outbox.New(pool, q, handler, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.Now = func() time.Time { return fixedNow }
	r.Backoff = func(n int) time.Duration { return time.Duration(n) * time.Minute }

	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}

	rows, _ := q.ListOutboxEvents(ctx, 10)
	if len(rows) != 1 {
		t.Fatalf("len=%d", len(rows))
	}
	got := rows[0]
	if got.ID != id {
		t.Fatalf("id mismatch")
	}
	if got.Status != sqlc.OutboxStatusPending {
		t.Fatalf("status=%s want pending", got.Status)
	}
	if got.RetryCount != 1 {
		t.Fatalf("retry=%d want 1", got.RetryCount)
	}
	// 次回実行時刻が1分後
	if !got.NextAttemptAt.Time.After(fixedNow) {
		t.Fatalf("next_attempt_at should be in future: %v", got.NextAttemptAt.Time)
	}
}

func TestRelay_HandlerFailsUntilMax_MarksFailed(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	enqueue(t, ctx, q, "test.retryexhaust")

	handler := func(_ context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error {
		return errors.New("always fail")
	}
	r := outbox.New(pool, q, handler, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.MaxRetries = 2                                 // MaxRetries=2でRunOnceを2回呼べば failed になる
	r.Backoff = func(int) time.Duration { return 0 } // 即再取得可能に
	// 取得条件はDBのnow()で比べるため、DBコンテナの時計がホストより遅れても再取得できるよう過去に固定する
	r.Now = func() time.Time { return time.Now().Add(-time.Minute) }

	for range 3 {
		_, _ = r.RunOnce(ctx)
	}
	rows, _ := q.ListOutboxEvents(ctx, 10)
	if len(rows) != 1 {
		t.Fatalf("len=%d", len(rows))
	}
	if rows[0].Status != sqlc.OutboxStatusFailed {
		t.Fatalf("status=%s want failed", rows[0].Status)
	}
	if rows[0].LastError == nil || *rows[0].LastError == "" {
		t.Fatalf("last_error 未設定")
	}
}

func TestLoop_StopsOnContextCancel(t *testing.T) {
	pool := requirePG(t)
	ctx, cancel := context.WithCancel(context.Background())
	q := sqlc.New(pool)
	enqueue(t, ctx, q, "test.loop")
	var seen int
	handler := func(_ context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error {
		seen++
		return nil
	}
	r := outbox.New(pool, q, handler, slog.New(slog.NewTextHandler(io.Discard, nil)))
	done := make(chan struct{})
	go func() {
		r.Loop(ctx, 10*time.Millisecond)
		close(done)
	}()
	// 1回以上RunOnceが走るのを待ってからキャンセル
	time.Sleep(60 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Loopがctx.Done()で終了しない")
	}
	if seen < 1 {
		t.Fatalf("Loop中にhandlerが呼ばれていない: seen=%d", seen)
	}
}

func TestDefaultBackoff_Doubles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		n    int
		want time.Duration
	}{
		{0, time.Minute},
		{1, time.Minute},
		{2, 2 * time.Minute},
		{3, 4 * time.Minute},
		{6, 32 * time.Minute},
	}
	for _, c := range cases {
		if got := outbox.DefaultBackoff(c.n); got != c.want {
			t.Errorf("DefaultBackoff(%d)=%v want %v", c.n, got, c.want)
		}
	}
}

func insertWebhookWithOutbox(t *testing.T, ctx context.Context, q *sqlc.Queries) (string, string) {
	t.Helper()
	ids := idgen.NewDefault()
	whID := ids.New()
	if _, err := q.TryInsertWebhookEvent(ctx, sqlc.TryInsertWebhookEventParams{
		ID: whID, StripeEventID: "evt_" + whID, EventType: "payment_intent.succeeded", Payload: []byte(`{}`),
	}); err != nil {
		t.Fatalf("insert webhook: %v", err)
	}
	obxID := ids.New()
	if _, err := q.EnqueueOutboxEvent(ctx, sqlc.EnqueueOutboxEventParams{
		ID: obxID, EventType: "payment_intent.succeeded",
		Payload: []byte(`{"webhook_event_id":"` + whID + `","stripe_event_id":"evt_` + whID + `"}`),
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return whID, obxID
}

func webhookStatus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(ctx, `SELECT status::text FROM webhook_events WHERE id = $1`, id).Scan(&s); err != nil {
		t.Fatalf("webhook status: %v", err)
	}
	return s
}

func alwaysFailRelay(pool *pgxpool.Pool, q *sqlc.Queries, maxRetries int) *outbox.Relay {
	handler := func(_ context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error {
		return errors.New("always fail")
	}
	r := outbox.New(pool, q, handler, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.MaxRetries = maxRetries
	r.Backoff = func(int) time.Duration { return 0 }
	r.Now = func() time.Time { return time.Now().Add(-time.Minute) }
	return r
}

func TestRunOnce_marks_webhook_event_failed_when_retries_exhausted(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	whID, _ := insertWebhookWithOutbox(t, ctx, q)

	r := alwaysFailRelay(pool, q, 1)
	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := webhookStatus(t, ctx, pool, whID); got != "failed" {
		t.Fatalf("webhook status=%s want failed", got)
	}
}

func TestRunOnce_keeps_webhook_event_received_while_rescheduled(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	whID, _ := insertWebhookWithOutbox(t, ctx, q)

	r := alwaysFailRelay(pool, q, 3)
	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got := webhookStatus(t, ctx, pool, whID); got != "received" {
		t.Fatalf("webhook status=%s want received", got)
	}
}

func TestRunOnce_failed_outbox_without_webhook_event_id_still_marks_outbox_failed(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	enqueue(t, ctx, q, "test.nowebhook")

	r := alwaysFailRelay(pool, q, 1)
	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	rows, _ := q.ListOutboxEvents(ctx, 10)
	if len(rows) != 1 || rows[0].Status != sqlc.OutboxStatusFailed {
		t.Fatalf("outbox rows=%+v want 1 failed", rows)
	}
}

// failingCommitPool Commitだけを失敗させるトランザクションを返すPool。
type failingCommitPool struct{ inner *pgxpool.Pool }

func (p failingCommitPool) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.inner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return failingCommitTx{Tx: tx}, nil
}

type failingCommitTx struct{ pgx.Tx }

func (t failingCommitTx) Commit(ctx context.Context) error {
	_ = t.Tx.Rollback(ctx)
	return errors.New("commit failed")
}

func countingRelay(pool outbox.Pool, q *sqlc.Queries, handlerErr error, maxRetries int) (*outbox.Relay, *int) {
	calls := 0
	handler := func(_ context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error { return handlerErr }
	r := outbox.New(pool, q, handler, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.MaxRetries = maxRetries
	r.Backoff = func(int) time.Duration { return time.Minute }
	r.AfterCommit = func() { calls++ }
	return r, &calls
}

func TestRunOnce_calls_AfterCommit_after_successful_commit(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	enqueue(t, ctx, q, "test.ok")

	r, calls := countingRelay(pool, q, nil, 3)
	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("AfterCommit calls=%d want 1", *calls)
	}
}

func TestRunOnce_calls_AfterCommit_when_events_are_rescheduled_or_failed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		maxRetries int
	}{{"rescheduled", 3}, {"failed", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			pool := requirePG(t)
			ctx := context.Background()
			q := sqlc.New(pool)
			enqueue(t, ctx, q, "test.fail")

			r, calls := countingRelay(pool, q, errors.New("boom"), tc.maxRetries)
			if _, err := r.RunOnce(ctx); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if *calls != 1 {
				t.Fatalf("AfterCommit calls=%d want 1", *calls)
			}
		})
	}
}

func TestRunOnce_skips_AfterCommit_when_no_events(t *testing.T) {
	pool := requirePG(t)
	r, calls := countingRelay(pool, sqlc.New(pool), nil, 3)
	if _, err := r.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if *calls != 0 {
		t.Fatalf("AfterCommit calls=%d want 0", *calls)
	}
}

func TestRunOnce_skips_AfterCommit_when_commit_fails(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	enqueue(t, ctx, q, "test.ok")

	r, calls := countingRelay(failingCommitPool{inner: pool}, q, nil, 3)
	if _, err := r.RunOnce(ctx); err == nil {
		t.Fatal("Commit失敗はエラーを返すべき")
	}
	if *calls != 0 {
		t.Fatalf("AfterCommit calls=%d want 0", *calls)
	}
}
