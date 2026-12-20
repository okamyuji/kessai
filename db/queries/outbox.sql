-- name: EnqueueOutboxEvent :one
INSERT INTO outbox_events (id, event_type, payload, next_attempt_at)
VALUES ($1, $2, $3, now())
RETURNING id, event_type, payload, status, retry_count, next_attempt_at, created_at, processed_at;

-- name: FetchPendingOutbox :many
-- 複数ワーカーの二重取得を防ぐためSKIP LOCKEDを使う
SELECT id, event_type, payload, status, retry_count, next_attempt_at, created_at, processed_at
FROM outbox_events
WHERE status = 'pending' AND next_attempt_at <= now()
ORDER BY next_attempt_at ASC
LIMIT $1
FOR UPDATE SKIP LOCKED;

-- name: PeekPendingOutbox :many
-- トランザクションの外で準備するために読む。ロックしないので、ほかのワーカーが処理中のイベントも返る
SELECT id, event_type, payload
FROM outbox_events
WHERE status = 'pending' AND next_attempt_at <= now()
ORDER BY next_attempt_at ASC
LIMIT $1;

-- name: MarkOutboxProcessing :exec
UPDATE outbox_events SET status = 'processing' WHERE id = $1;

-- name: MarkOutboxDone :exec
UPDATE outbox_events SET status = 'done', processed_at = now(), last_error = NULL WHERE id = $1;

-- name: RescheduleOutbox :exec
UPDATE outbox_events
SET status = 'pending', retry_count = retry_count + 1, next_attempt_at = $2, last_error = $3
WHERE id = $1;

-- name: DeferOutbox :exec
-- 外部の一時的な失敗（Stripeの障害など）では再試行の回数を増やさずに後へ回す。回数で捨てると、障害が長引いたときに反映できなくなるため
UPDATE outbox_events
SET status = 'pending', next_attempt_at = $2, last_error = $3
WHERE id = $1;

-- name: MarkOutboxFailed :exec
-- Webhook由来のイベントなら、対応するwebhook_eventsも同じ文でfailedにする。
WITH failed AS (
    UPDATE outbox_events SET status = 'failed', last_error = $2, retry_count = retry_count + 1
    WHERE outbox_events.id = $1
    RETURNING payload
)
UPDATE webhook_events SET status = 'failed', processed_at = now()
WHERE webhook_events.id = (SELECT payload->>'webhook_event_id' FROM failed);

-- name: ListOutboxEvents :many
SELECT id, event_type, payload, status, retry_count, next_attempt_at, last_error, created_at, processed_at
FROM outbox_events
ORDER BY created_at DESC
LIMIT $1;

-- name: ListOutboxEventsByWebhookEventIDs :many
SELECT id, event_type, payload, status, retry_count, next_attempt_at, last_error, created_at, processed_at
FROM outbox_events
WHERE payload->>'webhook_event_id' = ANY(sqlc.arg('webhook_event_ids')::text[])
ORDER BY created_at ASC;
