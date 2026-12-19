-- 管理画面のE2E用データ。何度でも流せるよう、同じIDの行を消してから入れ直す。
-- stripe_payment_intent_id は stripe-mock が受け付ける形式（pi_ で始まる文字列）にする。
BEGIN;
DELETE FROM ledger_entries WHERE payment_id IN ('01E2EPAYMENTCAPTURED000000', '01E2EPAYMENTAUTHORIZED0000');
DELETE FROM payment_transitions WHERE payment_id IN ('01E2EPAYMENTCAPTURED000000', '01E2EPAYMENTAUTHORIZED0000');
DELETE FROM idempotency_keys WHERE payment_id IN ('01E2EPAYMENTCAPTURED000000', '01E2EPAYMENTAUTHORIZED0000');
DELETE FROM audit_logs WHERE subject_type = 'payment' AND subject_id IN ('01E2EPAYMENTCAPTURED000000', '01E2EPAYMENTAUTHORIZED0000');
DELETE FROM payments WHERE id IN ('01E2EPAYMENTCAPTURED000000', '01E2EPAYMENTAUTHORIZED0000');
INSERT INTO payments (id, product_id, amount_jpy, state, stripe_payment_intent_id) VALUES
    ('01E2EPAYMENTCAPTURED000000', '01HZZZZZZZZZZZZZZZZZZZZZZZ', 1000, 'captured', 'pi_e2e_captured'),
    ('01E2EPAYMENTAUTHORIZED0000', '01HZZZZZZZZZZZZZZZZZZZZZZZ', 1000, 'authorized', 'pi_e2e_authorized');
COMMIT;
