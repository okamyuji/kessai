package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/okamyuji/kessai/internal/outbox"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// lockedNow イベントの行がほかのトランザクションにロックされていればtrueを返す
func lockedNow(t *testing.T, ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, id string) bool {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT id FROM outbox_events WHERE id = $1 FOR UPDATE NOWAIT`, id)
	return err != nil
}

func TestRunOnce_calls_prepare_before_locking_and_hands_result_to_handler(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	id := enqueue(t, ctx, q, "test.prepare")

	var lockedDuringPrepare bool
	var got any
	r := outbox.New(pool, q, func(ctx context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error {
		v, err := outbox.Prepared(ctx)
		got = v
		return err
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.Prepare = func(ctx context.Context, evt sqlc.PeekPendingOutboxRow) (any, error) {
		lockedDuringPrepare = lockedNow(t, ctx, pool, evt.ID)
		return "prepared-" + evt.EventType, nil
	}

	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if lockedDuringPrepare {
		t.Fatal("準備の間にイベントの行がロックされていた")
	}
	if got != "prepared-test.prepare" {
		t.Fatalf("Handlerに渡った準備の結果=%v", got)
	}
	assertOutboxStatus(t, ctx, q, id, sqlc.OutboxStatusDone, 0)
}

func TestRunOnce_reschedules_event_whose_prepare_failed(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	id := enqueue(t, ctx, q, "test.prepare-fail")
	r := outbox.New(pool, q, func(ctx context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error {
		_, err := outbox.Prepared(ctx)
		return err
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.Prepare = func(context.Context, sqlc.PeekPendingOutboxRow) (any, error) { return nil, errors.New("stripe down") }

	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	assertOutboxStatus(t, ctx, q, id, sqlc.OutboxStatusPending, 1)
}

func TestRunOnce_leaves_event_that_arrived_after_prepare_untouched_for_next_batch(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	enqueue(t, ctx, q, "test.first")
	var late string
	handled := map[string]bool{}
	r := outbox.New(pool, q, func(_ context.Context, _ pgx.Tx, evt sqlc.FetchPendingOutboxRow) error {
		handled[evt.ID] = true
		return nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.Prepare = func(context.Context, sqlc.PeekPendingOutboxRow) (any, error) {
		if late == "" {
			late = enqueue(t, ctx, q, "test.late")
		}
		return nil, nil
	}

	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if handled[late] {
		t.Fatal("準備していないイベントを処理した")
	}
	assertOutboxStatus(t, ctx, q, late, sqlc.OutboxStatusPending, 0)
}

func TestPrepared_reports_missing_result_outside_relay(t *testing.T) {
	if _, err := outbox.Prepared(context.Background()); err == nil {
		t.Fatal("準備の結果がないのにエラーにしなかった")
	}
}

func assertOutboxStatus(t *testing.T, ctx context.Context, q *sqlc.Queries, id string, want sqlc.OutboxStatus, wantRetry int32) {
	t.Helper()
	rows, err := q.ListOutboxEvents(ctx, 100)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, r := range rows {
		if r.ID == id {
			if r.Status != want || r.RetryCount != wantRetry {
				t.Fatalf("status=%s retry=%d want %s %d", r.Status, r.RetryCount, want, wantRetry)
			}
			return
		}
	}
	t.Fatalf("イベント %s がない", id)
}

func TestRunOnce_keeps_batch_going_after_handler_whose_sql_failed(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	bad := enqueue(t, ctx, q, "test.bad-sql")
	good := enqueue(t, ctx, q, "test.good")
	r := outbox.New(pool, q, func(ctx context.Context, tx pgx.Tx, evt sqlc.FetchPendingOutboxRow) error {
		if evt.ID == bad {
			_, err := tx.Exec(ctx, `SELECT 1/0`)
			return err
		}
		return nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	assertOutboxStatus(t, ctx, q, bad, sqlc.OutboxStatusPending, 1)
	assertOutboxStatus(t, ctx, q, good, sqlc.OutboxStatusDone, 0)
}

func TestRunOnce_does_not_count_retry_later_errors_toward_failure(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	id := enqueue(t, ctx, q, "test.retry-later")
	r := outbox.New(pool, q, func(ctx context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error {
		_, err := outbox.Prepared(ctx)
		return err
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.Prepare = func(context.Context, sqlc.PeekPendingOutboxRow) (any, error) {
		return nil, fmt.Errorf("%w: stripe down", outbox.ErrRetryLater)
	}
	var backoffArgs []int
	r.Backoff = func(n int) time.Duration {
		backoffArgs = append(backoffArgs, n)
		return -time.Minute
	}

	for range r.MaxRetries + 2 {
		if _, err := r.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
	}
	assertOutboxStatus(t, ctx, q, id, sqlc.OutboxStatusPending, 0)
	var lastError *string
	if err := pool.QueryRow(ctx, `SELECT last_error FROM outbox_events WHERE id = $1`, id).Scan(&lastError); err != nil || lastError == nil {
		t.Fatalf("last_error=%v err=%v: 後へ回していない", lastError, err)
	}
	if len(backoffArgs) == 0 {
		t.Fatal("次の時刻を決めていない")
	}
	for _, n := range backoffArgs {
		if n != 1 {
			t.Fatalf("Backoffに渡した回数=%v want すべて1", backoffArgs)
		}
	}
}

func TestRunOnce_gives_prepare_a_deadline_and_retries_later_when_it_passes(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	id := enqueue(t, ctx, q, "test.slow-prepare")
	r := outbox.New(pool, q, func(ctx context.Context, _ pgx.Tx, _ sqlc.FetchPendingOutboxRow) error {
		_, err := outbox.Prepared(ctx)
		return err
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.PrepareTimeout = 50 * time.Millisecond
	r.Prepare = func(ctx context.Context, _ sqlc.PeekPendingOutboxRow) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	start := time.Now()

	if _, err := r.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("準備の期限が効いていない")
	}
	assertOutboxStatus(t, ctx, q, id, sqlc.OutboxStatusPending, 0)
}
