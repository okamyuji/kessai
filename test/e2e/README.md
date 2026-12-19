# E2Eテスト

購入画面（checkout.spec.ts）と管理画面（admin.spec.ts）をPlaywrightで確かめます。

## 前提

- リポジトリ直下のREADMEの手順で`make up`を実行し、PostgreSQLとstripe-mockが起動している
- `.env.example`から作った`.env`で`cmd/server`が稼働している（マイグレーションは起動時に適用される）

## セットアップ

```bash
cd test/e2e
pnpm install
pnpm exec playwright install chromium
```

## 管理画面のデータを入れる

管理画面のテストは`captured`と`authorized`の決済を1件ずつ使います。リポジトリ直下で次を実行してください。同じIDの行を消してから入れ直すので、何度流しても同じ状態に戻ります。

```bash
docker compose exec -T db psql -U kessai -d kessai -v ON_ERROR_STOP=1 < test/e2e/seed.sql
```

## 実行

接続先は`.env`の`HTTP_ADDR`に合わせます。管理者の認証情報とWebhookの署名鍵は、サーバーと同じ`.env`の値を渡します。

```bash
set -a; . ../../.env; set +a
KESSAI_BASE_URL="http://$HTTP_ADDR" \
KESSAI_ADMIN_EMAIL="$ADMIN_EMAIL" \
KESSAI_ADMIN_PASSWORD="$ADMIN_INITIAL_PASSWORD" \
KESSAI_WEBHOOK_SECRET="$STRIPE_WEBHOOK_SECRET" \
pnpm exec playwright test
```

管理者の環境変数がないと管理画面のテストはスキップされます。テストは1回の実行で2回ログインします（全体の最初とログアウトを確かめるテスト）。ログインはアカウントごとに15分で5回までなので、15分以内に3回目を流す前にサーバーを起動し直してください。返金とキャプチャはstripe-mockに対して行い、Webhookはテストが`STRIPE_WEBHOOK_SECRET`で署名して送ります。

## Stripeテストカードで実際に決済を通す

購入画面のテストのうち、Payment Elementにカードを入力するものは`KESSAI_STRIPE_TEST_KEY`がないとスキップされます。この変数は実行するかどうかの切り替えだけに使い、キー本体はサーバーが`.env`から読みます。リポジトリ直下のREADMEの手順でStripe Testモードのキーを`.env`に設定してから、カード番号（`4242 4242 4242 4242`、`4000 0025 0000 3155` 3DS必須、`4000 0000 0000 9995` 残高不足）を入力して確かめてください。3DS認証チャレンジはStripeが提供する模擬画面で`Complete`を押します。

## 競合パターン

- 同一冪等性キーでの二重POST（Go側統合テストで確かめ、E2Eで補う）
- Webhookの順序逆転（Stripe CLIの`trigger`を並行実行して確認）
- Circuit Breakerがopenのときの503応答（Go側のハンドラテストで確かめる）
