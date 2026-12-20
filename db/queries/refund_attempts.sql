-- name: LockPaymentForRefund :one
SELECT id, amount_jpy, refunded_jpy, state, stripe_payment_intent_id
FROM payments
WHERE id = $1
FOR UPDATE;

-- name: GetOpenRefundAttempt :one
-- in_flightは、送信前の試行が作成から待ち時間たっておらず、Stripeへの送信がまだ続いている可能性があることを表す
SELECT id, status,
       (status = 'reserved' AND created_at > now() - make_interval(secs => sqlc.arg(wait_seconds)::float8))::bool AS in_flight
FROM refund_attempts
WHERE payment_id = $1 AND status IN ('reserved', 'processing')
-- 送信中の可能性がある試行を先に返し、新しい返金を止める
ORDER BY in_flight DESC, created_at
LIMIT 1;

-- name: NextRefundSeq :one
-- 失敗した試行も数えるので、同じ連番（同じ冪等キー）を別の試行に使わない
SELECT (COALESCE(MAX(seq), 0) + 1)::int AS seq
FROM refund_attempts
WHERE payment_id = $1;

-- name: InsertRefundAttempt :exec
INSERT INTO refund_attempts (id, payment_id, seq, amount_jpy, reason, actor)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: GetRefundAttempt :one
SELECT id, payment_id, seq, amount_jpy, reason, actor, status, stripe_refund_id, stripe_status
FROM refund_attempts
WHERE id = $1;

-- name: LockRefundAttempt :one
SELECT id, payment_id, seq, amount_jpy, reason, actor, status, stripe_refund_id, stripe_status, stripe_observed_at
FROM refund_attempts
WHERE id = $1
FOR UPDATE;

-- name: UpdateRefundAttempt :exec
UPDATE refund_attempts
SET status = $2, stripe_refund_id = COALESCE($3, stripe_refund_id), stripe_status = $4,
    stripe_observed_at = $5, updated_at = now()
WHERE id = $1;

-- name: NextRefundTransferSeqs :one
-- 返金の記帳は返金勘定の借方、取り消しは貸方に1行ずつ書くので、行数で台帳の連番を決める
SELECT (COUNT(*) FILTER (WHERE side = 'debit') + 1)::int AS refund_seq,
       (COUNT(*) FILTER (WHERE side = 'credit') + 1)::int AS reversal_seq
FROM ledger_entries
WHERE payment_id = $1 AND account = 'refunds';

-- name: ListRefundAttemptsByPayment :many
SELECT id, seq, amount_jpy, reason, actor, status, stripe_refund_id, stripe_status, created_at, updated_at
FROM refund_attempts
WHERE payment_id = $1
ORDER BY seq;

-- name: DBClock :one
-- Stripeを読み始める前の時刻。複数のタスクの時計のずれに左右されないよう、DBの時計で比べる
SELECT clock_timestamp()::timestamptz AS now;
