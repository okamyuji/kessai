-- name: CreatePayment :one
INSERT INTO payments (id, product_id, amount_jpy, state)
VALUES ($1, $2, $3, 'created')
RETURNING id, product_id, amount_jpy, refunded_jpy, state, stripe_payment_intent_id, created_at, updated_at;

-- name: GetPayment :one
SELECT id, product_id, amount_jpy, refunded_jpy, state, stripe_payment_intent_id, created_at, updated_at
FROM payments
WHERE id = $1;

-- name: GetPaymentForUpdate :one
SELECT id, product_id, amount_jpy, refunded_jpy, state, stripe_payment_intent_id, created_at, updated_at
FROM payments
WHERE id = $1
FOR UPDATE;

-- name: ListPayments :many
SELECT id, product_id, amount_jpy, refunded_jpy, state, stripe_payment_intent_id, created_at, updated_at
FROM payments
WHERE (sqlc.narg('state')::payment_state IS NULL OR state = sqlc.narg('state')::payment_state)
ORDER BY created_at DESC
LIMIT $1 OFFSET $2;

-- name: UpdatePaymentState :one
UPDATE payments
SET state = $2, updated_at = now()
WHERE id = $1 AND state = $3
RETURNING id, product_id, amount_jpy, refunded_jpy, state, stripe_payment_intent_id, created_at, updated_at;

-- name: SetStripePaymentIntent :exec
UPDATE payments SET stripe_payment_intent_id = $2, updated_at = now() WHERE id = $1;

-- name: AddRefundedAmount :one
UPDATE payments
SET refunded_jpy = refunded_jpy + $2, updated_at = now()
WHERE id = $1
RETURNING id, amount_jpy, refunded_jpy, state;

-- name: InsertPaymentTransition :exec
INSERT INTO payment_transitions (id, payment_id, from_state, to_state, event, actor)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: ListPaymentTransitions :many
SELECT id, payment_id, from_state, to_state, event, actor, created_at
FROM payment_transitions
WHERE payment_id = $1
ORDER BY created_at ASC;

-- name: ListPaymentsFiltered :many
-- 期間は [created_from, created_to) の半開区間。NULLの条件は絞り込まない。
SELECT id, product_id, amount_jpy, refunded_jpy, state, stripe_payment_intent_id, created_at, updated_at
FROM payments
WHERE (sqlc.narg('state')::payment_state IS NULL OR state = sqlc.narg('state')::payment_state)
  AND (sqlc.narg('created_from')::timestamptz IS NULL OR created_at >= sqlc.narg('created_from')::timestamptz)
  AND (sqlc.narg('created_to')::timestamptz IS NULL OR created_at < sqlc.narg('created_to')::timestamptz)
ORDER BY created_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');
