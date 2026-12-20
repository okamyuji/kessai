-- 返金はStripeを呼ぶ前に試行として記録する。Stripeの成功後にDBへの反映が失敗しても、
-- 送信前の試行が残るので、次の操作でStripeの返金一覧と試行IDで照合して確定できる。
-- reserved: 送信前または結果不明、processing: Stripeが受け付けて処理中（記帳しない）、
-- succeeded: Stripeで成功して記帳済み、failed: Stripeが失敗にしたか返金を作らなかった（終わりの状態）
CREATE TYPE refund_attempt_status AS ENUM ('reserved', 'processing', 'succeeded', 'failed');

CREATE TABLE refund_attempts (
    id               CHAR(26) PRIMARY KEY,
    payment_id       CHAR(26) NOT NULL REFERENCES payments(id),
    seq              INT NOT NULL CHECK (seq > 0),
    amount_jpy       BIGINT NOT NULL CHECK (amount_jpy > 0),
    reason           TEXT NOT NULL,
    actor            TEXT NOT NULL,
    status           refund_attempt_status NOT NULL DEFAULT 'reserved',
    stripe_refund_id TEXT UNIQUE,
    stripe_status    TEXT,
    -- stripe_statusを読み始めた時刻。これより前に読み始めた応答やWebhookのstatusは古いので反映しない
    stripe_observed_at TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (payment_id, seq)
);

-- 新しい試行は決済の行をロックしたうえで、確定していない試行がないときだけ作る。記帳済みの返金がStripeで
-- 処理中に戻ると確定していない試行が2つになることがあるので、一意にはしない
CREATE INDEX refund_attempts_open_idx ON refund_attempts (payment_id) WHERE status IN ('reserved', 'processing');
