---
name: verify
description: kessaiのサーバーをstripe-mockとつないで起動し、購入画面、管理画面、二重送信を実際に確かめる。サーバー、画面、マイグレーション、Webhookの動きを変えたら、出す前に使う。文書やテストだけの変更では使わない。
---

リポジトリの直下で、次の順に実行する。シェルの変数は呼び出しをまたぐと消えるので、続けて使うコマンドは1回にまとめるか、値を控えて設定し直す。

1. 開発用のDBと混ざらないように、別の名前で起動する。設定は使い捨てのファイルに書き、`.env`には触らない。

   ```bash
   export COMPOSE_PROJECT_NAME=kessai-verify
   cp .env.example /tmp/kessai-verify.env
   perl -pi -e 's/^HTTP_ADDR=.*/HTTP_ADDR=127.0.0.1:8081/; s/^(SESSION_SIGNING_KEY|ADMIN_INITIAL_PASSWORD)=.*/"$1=".`openssl rand -hex 32 | tr -d "\\n"`/e' /tmp/kessai-verify.env
   set -a; . /tmp/kessai-verify.env; set +a
   docker compose up -d --wait && go build -o /tmp/kessai-verify ./cmd/server || exit 1
   /tmp/kessai-verify > /tmp/kessai-verify.log 2>&1 & echo $! > /tmp/kessai-verify.pid
   curl -s --retry 30 --retry-connrefused --retry-delay 1 -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8081/
   kill -0 "$(cat /tmp/kessai-verify.pid)" || tail -2 /tmp/kessai-verify.log
   ```

   途中で止まったら先へ進まず、手順5で片付ける。開発用のコンテナが同じポートを使っているときは`make down`で止めてからやり直す。続けると開発用のDBにつながる。

   最後の行がログを出したら、ポートを別のサーバーが使っている。そのサーバーの応答を結果と取り違えないように、先に原因をなくす。

2. 購入を送る。同じフォームを2回送っても、同じ`/pay/{id}`に着くことを確かめる。

   ```bash
   jar=/tmp/kessai-verify.jar; page=$(curl -s -c "$jar" http://127.0.0.1:8081/)
   args=$(printf '%s' "$page" | perl -ne 'while(/<input[^>]*type="hidden"[^>]*>/g){$i=$&; ($n)=$i=~/name="([^"]*)"/; ($v)=$i=~/value="([^"]*)"/; print "--data-urlencode $n=$v "}')
   for i in 1 2; do eval curl -s -b "$jar" -o /dev/null -w "'%{http_code} %{redirect_url}\n'" "$args" http://127.0.0.1:8081/checkout; done
   ```

3. PlaywrightのE2Eを流す。手順は`test/e2e/README.md`の「セットアップ」「管理画面のデータを入れる」「実行」のとおり。「セットアップ」（`cd test/e2e`を含む）とデータを入れるコマンドはリポジトリの直下から、「実行」は`test/e2e`で打つ。`.env`の代わりに`/tmp/kessai-verify.env`を読み、`docker compose`には`-p kessai-verify`を付ける。`KESSAI_STRIPE_TEST_KEY`がなければ購入のテストは飛ばされるので、手順2の結果で補う。

4. 変えた所を壊しにいく。CSRFのないPOST、存在しない決済ID、署名の違うWebhook、画面を開いた後の状態の変化から、変更に関わるものを選ぶ。500番台がログにないことも確かめる。

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:8081/checkout
   curl -s -o /dev/null -w '%{http_code}\n' -X POST -d '{}' http://127.0.0.1:8081/webhooks/stripe
   grep -cE '"status":5[0-9][0-9]' /tmp/kessai-verify.log
   ```

5. 片付ける。`-v`は手順1の名前のDBだけを消す。

   ```bash
   kill "$(cat /tmp/kessai-verify.pid)"; docker compose -p kessai-verify down -v; rm /tmp/kessai-verify*
   ```

6. 実行したコマンドと出力を報告する。飛ばされたテストと、起動やビルドの失敗は、そのまま書く。
