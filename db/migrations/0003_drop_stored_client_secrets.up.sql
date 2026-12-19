-- client_secretはStripeが保存しないよう求めているので、保存済みのスナップショットから消す
UPDATE idempotency_keys
SET response_snapshot = response_snapshot - 'ClientSecret'
WHERE response_snapshot ? 'ClientSecret';

UPDATE webhook_events
SET payload = payload #- '{data,object,client_secret}'
WHERE payload->'data'->'object' ? 'client_secret';
