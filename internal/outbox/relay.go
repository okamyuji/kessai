// Package outbox Transactional Outbox パターンのリレーワーカー実装です（ADR-0009）。
// SELECT FOR UPDATE SKIP LOCKED でイベントを取り出し、Handler に渡します。
// Handler が nil を返せば done、error を返せば指数バックオフでリスケ、
// 上限到達で failed とします。ErrRetryLater を包んだ error は回数に数えずにリスケします（03-basic-design 4.3節）。
package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// Handler Outboxイベントを1件処理する関数型。
// tx は Relay が Begin したトランザクション。Handler内でCommit/Rollbackはしない。
type Handler func(ctx context.Context, tx pgx.Tx, evt sqlc.FetchPendingOutboxRow) error

// Pool Begin可能なpgxプールのインターフェース（テスト差し替え用）
type Pool interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Relay Outboxイベントを1バッチ分ずつ処理するワーカー
type Relay struct {
	Pool       Pool
	Queries    *sqlc.Queries
	Handler    Handler
	Logger     *slog.Logger
	Batch      int32
	MaxRetries int
	Now        func() time.Time
	// Backoff retry_count(N回目のリトライ後)から次回実行時刻の相対を返します
	Backoff func(retryCount int) time.Duration
	// AfterCommit イベントの状態を変えたバッチのコミット後に呼ばれます。nilなら呼びません。
	AfterCommit func()
	// Prepare バッチのトランザクションを開く前に、イベントごとに外部の読み込み（Stripeなど）を済ませます。
	// 結果はHandlerの中でPreparedで受け取ります。nilなら呼びません。設定したときは、準備していないイベント
	// （準備の後に届いたもの）を処理せずに次のバッチへ回します。
	Prepare func(ctx context.Context, evt sqlc.PeekPendingOutboxRow) (any, error)
	// PrepareTimeout 1件の準備にかける時間の上限。過ぎた準備はErrRetryLaterとして後へ回します。0以下なら既定の90秒です
	PrepareTimeout time.Duration
}

// ErrRetryLater 外部の一時的な失敗。これを包んだエラーは再試行の回数に数えず、イベントを後へ回します
var ErrRetryLater = errors.New("outbox: 一時的な失敗のため後で再試行する")

// defaultPrepareTimeout stripe-goの1回のHTTPのタイムアウト（80秒）に余裕を足した値
const defaultPrepareTimeout = 90 * time.Second

type preparedKey struct{}

type preparedResult struct {
	value any
	err   error
}

// Prepared Relay.Prepareの結果を返します。準備に失敗していればそのエラーを返します
func Prepared(ctx context.Context) (any, error) {
	res, ok := ctx.Value(preparedKey{}).(preparedResult)
	if !ok {
		return nil, errors.New("outbox: 準備の結果がない")
	}
	return res.value, res.err
}

// DefaultBackoff 03-basic-designの規定: 2^(retry_count-1)分 (1,2,4,8,16)。
// MaxRetries=6では6回目の失敗が即failedになるため32分には到達しない
func DefaultBackoff(retryCount int) time.Duration {
	if retryCount < 1 {
		retryCount = 1
	}
	minutes := 1
	for i := 1; i < retryCount; i++ {
		minutes *= 2
	}
	return time.Duration(minutes) * time.Minute
}

// New 既定値付きのRelayを構築
func New(pool Pool, q *sqlc.Queries, h Handler, logger *slog.Logger) *Relay {
	return &Relay{
		Pool: pool, Queries: q, Handler: h, Logger: logger,
		Batch: 10, MaxRetries: 6, Now: time.Now, Backoff: DefaultBackoff,
	}
}

// RunOnce 1バッチ分のイベントを処理して結果件数を返します。
// 呼び出し側で time.Tickerと組み合わせて定周期呼び出しにします。
func (r *Relay) RunOnce(ctx context.Context) (int, error) {
	prepared, err := r.prepare(ctx)
	if err != nil {
		return 0, err
	}
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("outbox: Begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qTx := r.Queries.WithTx(tx)
	events, err := qTx.FetchPendingOutbox(ctx, r.batchSize())
	if err != nil {
		return 0, fmt.Errorf("outbox: Fetch: %w", err)
	}
	if len(events) == 0 {
		return 0, nil
	}
	processed := 0
	for _, evt := range events {
		evtCtx := ctx
		if prepared != nil {
			res, ok := prepared[evt.ID]
			if !ok {
				continue
			}
			evtCtx = context.WithValue(ctx, preparedKey{}, res)
		}
		if err := r.handleOne(evtCtx, tx, qTx, evt); err != nil {
			r.Logger.Error("outbox: handle失敗", "id", evt.ID, "err", err)
			// 個別イベントの失敗ではバッチ全体は落とさない（既に個別に再スケジュール済み）
		} else {
			processed++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return processed, fmt.Errorf("outbox: Commit: %w", err)
	}
	if r.AfterCommit != nil {
		r.AfterCommit()
	}
	return processed, nil
}

func (r *Relay) batchSize() int32 {
	if r.Batch <= 0 {
		return 10
	}
	return min(r.Batch, 1000)
}

// prepare トランザクションの外でPrepareを呼び、イベントIDごとの結果を返します。Prepareがnilならnilです
func (r *Relay) prepare(ctx context.Context) (map[string]preparedResult, error) {
	if r.Prepare == nil {
		return nil, nil
	}
	events, err := r.Queries.PeekPendingOutbox(ctx, r.batchSize())
	if err != nil {
		return nil, fmt.Errorf("outbox: Peek: %w", err)
	}
	prepared := make(map[string]preparedResult, len(events))
	for _, evt := range events {
		prepared[evt.ID] = r.prepareOne(ctx, evt)
	}
	return prepared, nil
}

func (r *Relay) prepareOne(ctx context.Context, evt sqlc.PeekPendingOutboxRow) preparedResult {
	timeout := r.PrepareTimeout
	if timeout <= 0 {
		timeout = defaultPrepareTimeout
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v, err := r.Prepare(pctx, evt)
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", ErrRetryLater, err)
	}
	return preparedResult{value: v, err: err}
}

// handleOne 1イベント分の処理。Handlerの成否で done / reschedule / failed を分岐します。
// Handlerはセーブポイントの中で動かします。HandlerのSQLが失敗しても、ロールバックすればバッチの残りとコミットを続けられます
func (r *Relay) handleOne(ctx context.Context, tx pgx.Tx, qTx *sqlc.Queries, evt sqlc.FetchPendingOutboxRow) error {
	err := r.runInSavepoint(ctx, tx, evt)
	if err == nil {
		if markErr := qTx.MarkOutboxDone(ctx, evt.ID); markErr != nil {
			return fmt.Errorf("MarkOutboxDone: %w", markErr)
		}
		return nil
	}
	retriesSoFar := int(evt.RetryCount) + 1
	if errors.Is(err, ErrRetryLater) {
		return errors.Join(err, qTx.DeferOutbox(ctx, sqlc.DeferOutboxParams{
			ID:            evt.ID,
			NextAttemptAt: pgtype.Timestamptz{Time: r.Now().Add(r.Backoff(retriesSoFar)), Valid: true},
			LastError:     pgTextFromErr(err),
		}))
	}
	if retriesSoFar >= r.MaxRetries {
		if markErr := qTx.MarkOutboxFailed(ctx, sqlc.MarkOutboxFailedParams{ID: evt.ID, LastError: pgTextFromErr(err)}); markErr != nil {
			return fmt.Errorf("MarkOutboxFailed: %w", markErr)
		}
		return err
	}
	next := r.Now().Add(r.Backoff(retriesSoFar))
	if reErr := qTx.RescheduleOutbox(ctx, sqlc.RescheduleOutboxParams{
		ID:            evt.ID,
		NextAttemptAt: pgtype.Timestamptz{Time: next, Valid: true},
		LastError:     pgTextFromErr(err),
	}); reErr != nil {
		return fmt.Errorf("RescheduleOutbox: %w", reErr)
	}
	return err
}

func (r *Relay) runInSavepoint(ctx context.Context, tx pgx.Tx, evt sqlc.FetchPendingOutboxRow) error {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("outbox: savepoint: %w", err)
	}
	if err := r.Handler(ctx, sp, evt); err != nil {
		return errors.Join(err, sp.Rollback(ctx))
	}
	return sp.Commit(ctx)
}

func pgTextFromErr(err error) *string {
	if err == nil {
		return nil
	}
	s := err.Error()
	if len(s) > 1000 {
		s = s[:1000]
	}
	return &s
}

// Loop RunOnceを定周期で回し続けます。ctx.Done() で終了します。
func (r *Relay) Loop(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if _, err := r.RunOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				r.Logger.Error("outbox: RunOnce", "err", err)
			}
		}
	}
}
