-- name: TryInsertWebhookEvent :one
-- stripe_event_idのUNIQUE制約で再配信を冪等化する。競合時は0行を返す
-- client_secretはStripeが保存しないよう求めているので、payloadから外して保存する
INSERT INTO webhook_events (id, stripe_event_id, event_type, payload)
VALUES ($1, $2, $3, sqlc.arg(payload)::jsonb #- '{data,object,client_secret}')
ON CONFLICT (stripe_event_id) DO NOTHING
RETURNING id, stripe_event_id, event_type, payload, status, received_at, processed_at;

-- name: MarkWebhookProcessed :exec
UPDATE webhook_events SET status = 'processed', processed_at = now() WHERE id = $1;

-- name: ListWebhookEvents :many
SELECT id, stripe_event_id, event_type, payload, status, received_at, processed_at
FROM webhook_events
ORDER BY received_at DESC
LIMIT $1;

-- name: ListWebhookEventsByPaymentIntent :many
SELECT id, stripe_event_id, event_type, payload, status, received_at, processed_at
FROM webhook_events
-- PaymentIntentのイベントはobject.id、返金のイベントはobject.payment_intentにPaymentIntent IDが入る
WHERE payload->'data'->'object'->>'id' = sqlc.arg('payment_intent_id')::text
   OR payload->'data'->'object'->>'payment_intent' = sqlc.arg('payment_intent_id')::text
ORDER BY received_at ASC;

-- name: GetWebhookPayloadByStripeEventID :one
SELECT payload FROM webhook_events WHERE stripe_event_id = $1;
