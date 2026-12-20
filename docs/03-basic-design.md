# kessai 基本設計書

作成日 2026-08-11 ／ 版 1.0

本書の各節は02-requirements-specificationのFR/NFR番号を参照します。設計上の決定の根拠はADR-0001〜0016にあります。

## 1. アーキテクチャ

モジュラーモノリス+単一PostgreSQLの構成です（ADR-0003、ADR-0016）。

```text
ブラウザ
  ├─ 購入ページ・最終確認画面（templ描画。Stripeトークン化JSを埋め込み） [FR-A1, FR-D2]
  └─ 管理画面（htmx + Tailwind。SSEでイベントログ自動更新）           [FR-C1〜C3]

Goアプリ（単一バイナリ、net/http + templ）
  ├─ internal/payment   決済ユースケース・状態遷移テーブル・Stripeクライアント
  │                      （Circuit Breaker内蔵） [FR-A1〜A4, FR-B1]
  ├─ internal/ledger    複式簿記台帳・残高導出・不変条件検証 [FR-D5, NFR-1]
  ├─ internal/webhook   署名検証・イベント記録・即時200応答 [FR-B2]
  ├─ internal/outbox       Outboxリレーワーカー（SKIP LOCKED取得・指数バックオフ） [NFR-2, NFR-3]
  ├─ internal/housekeeping 定期ジョブ（オーソリ・3DS未完了の失効、冪等性キー削除） [FR-A2, FR-A4]
  ├─ internal/admin        管理画面ハンドラ・認証・監査ログ [FR-C1〜C3, FR-D3, FR-D5]
  └─ internal/platform     設定読み込み・シークレット検証・ロガー・SSEハブ [FR-D4, FR-C3]

PostgreSQL 18（Docker Compose） [ADR-0015]
Stripeサンドボックス（Webhook はStripe CLIでローカル転送）
```

パッケージ間の依存は`platform ← 各ドメイン ← cmd/server`の一方向とし、ドメイン間はDBのトランザクション境界（同一`*pgxpool.Pool`）だけを共有します。

## 2. 状態遷移テーブル

### 2.1 決済の状態遷移（ADR-0011、FR-A2・B1）

状態×イベントの許可遷移だけを表にします。表にない組み合わせはすべて`invalid-transition`エラーです（ADR-0012）。

| 現在状態 \ イベント | AuthorizeSucceeded | AuthorizeFailed | Capture | Cancel | Expire | RefundPartial | RefundFull | RefundRevertPartial | RefundRevertAll |
|---|---|---|---|---|---|---|---|---|---|
| created | authorized | failed | - | - | expired | - | - | - | - |
| authorized | - | - | captured | canceled | expired | - | - | - | - |
| captured | - | - | - | - | - | partially_refunded | refunded | - | - |
| partially_refunded | - | - | - | - | - | partially_refunded | refunded | partially_refunded | captured |
| refunded | - | - | - | - | - | - | - | partially_refunded | captured |
| failed / canceled / expired | - | - | - | - | - | - | - | - | - |

- 終端状態はfailed、canceled、expiredの3つです。全状態が到達可能で、非終端状態は必ず脱出辺を持ちます。
- `RefundFull`は返金累計が取引金額に到達するイベントです。超過はイベント発火前に拒否します（FR-B1）。
- `RefundRevertPartial`と`RefundRevertAll`は、記帳済みの返金をStripeが成功でなくしたときの取り消しです（4.5）。取り消し後も返金累計が残れば前者、0になれば後者です。Stripeでは`succeeded`の返金が後から`requires_action`や`failed`に変わることがあるので、`refunded`も取り消しで戻れるようにしています。キャプチャは全額のみで、部分キャプチャはスコープ外です（FR-A2）。
- `created`の`Expire`は、3DS認証を途中離脱した等でオーソリ結果が届かないまま設定値`checkout_expiry_minutes`（既定60分）を過ぎた取引を`internal/housekeeping`が失効させ、あわせてStripeのPaymentIntentをキャンセルします。
- `authorized`の`Expire`はオーソリ有効期限を過ぎた取引を同ジョブが遷移させます。有効期限は設定値`auth_expiry_days`（既定21日）とし、Stripeの実際の期限より短く設定して先に自社側で失効させます。カードブランド側の期限短縮（2026年7月・国内25日という解説記事、未確認）は実装時にStripeの一次情報で確認して既定値を見直します。
- `failed`は終端です。Stripeでは失敗後に同一PaymentIntentで顧客が再試行できますが、本設計では`AuthorizeFailed`受信時にPaymentIntentをキャンセルし、再試行は新しい決済（新しい`payments`行と新しいPaymentIntent）として扱います。1つの`payments`行と1つのPaymentIntentを1対1に保つことで、failed後に成功Webhookが届く競合を仕組みで排除します。

### 2.1.1 Stripe Webhookイベントと遷移イベントの対応

| Stripeイベント種別 | 遷移イベント | 補足 |
|---|---|---|
| payment_intent.amount_capturable_updated | AuthorizeSucceeded | 手動キャプチャ（`CAPTURE_MODE=manual`）でのオーソリ完了 |
| payment_intent.succeeded | Capture（`created`からの場合はAuthorizeSucceededとCaptureの連続適用） | 自動キャプチャ時はこのイベントのみが届きます |
| payment_intent.payment_failed | AuthorizeFailed | 受信後にPaymentIntentをキャンセルします |
| payment_intent.canceled | Cancel | 自社起点のキャンセル・失効の完了確認 |
| refund.created | 返金の試行の確定（4.5） | 返金が作られると届きます。応答を受け取れずに残った試行も、これで確定します |
| refund.updated | 返金の試行の確定（4.5） | 返金が更新されると届きます。`pending`から`succeeded`への移行などです |
| refund.failed | 返金の試行の確定（4.5） | 返金が失敗すると届きます。記帳済みなら取り消します |

返金のイベントを受けたらStripeから返金を取り直し、その時点のstatusで試行を確定します。Webhookは届く順が入れ替わることがあるためです。Stripeから取り直すのは、Outboxのトランザクションを開く前（中継の準備の段階）です。Stripeの応答が遅くても、Outboxの行のロックとDB接続を持ち続けません。返金は管理画面（FR-C2）からだけ行い、Stripeダッシュボードからの返金は対象外とします。試行IDのメタデータがない返金のイベントは反映しません。そのため`charge.refunded`は購読しません。表にない種別のイベントが届いた場合は、遷移も記帳もせずにOutboxを完了し、Webhookの処理状態は`processed`になります。

### 2.2 Circuit Breakerの状態遷移（ADR-0010、NFR-2）

| 現在状態 \ イベント | FailureThresholdReached | OpenTimerExpired | ProbeSucceeded | ProbeFailed |
|---|---|---|---|---|
| closed | open | - | - | - |
| open | - | half_open | - | - |
| half_open | - | - | closed | open |

閾値は設定値とします（既定: 直近10回中5回失敗でopen、open保持30秒、half_openの試行1回）。失敗に数えるのはStripeの429と5xx、タイムアウトなどの通信の失敗です。4xx（429を除く）はStripeが正常に応答した要求の誤りなので成功に数え、呼び出し側の取り消しは数えません。ブレーカー状態は管理画面の全画面のヘッダに表示し、イベントログ画面ではSSEの更新に合わせて表示し直します（FR-C3）。

## 3. データモデル

物理テーブルは次のとおりです。金額カラムはすべて`BIGINT NOT NULL`の円単位です（ADR-0006）。主キーはULID（ADR-0004）です。

| テーブル | 主要カラム | 目的・制約 |
|---|---|---|
| products | id, name, price_jpy, tokusho_snapshot | デモ商品（シード1件）。特商法表示の元データ [FR-D2] |
| payments | id (ULID), product_id, amount_jpy, refunded_jpy, state, stripe_payment_intent_id, created_at, updated_at | 決済の状態機械本体。`state`は2.1の8状態のENUM。`refunded_jpy <= amount_jpy`のCHECK制約 [FR-A2, FR-B1] |
| payment_transitions | id, payment_id, from_state, to_state, event, actor, created_at | 状態遷移の履歴（追記のみ）。詳細画面の時系列表示の源 [FR-C1, FR-D5] |
| idempotency_keys | key (UNIQUE), request_hash, response_snapshot, payment_id, expires_at | 冪等性キー。同一キー別本文は409 [FR-A4, ADR-0007] |
| ledger_entries | id, transfer_id, account, side (debit/credit), amount_jpy, payment_id, created_at | 複式簿記台帳（追記のみ）。`transfer_id`ごとに借方・貸方が対で存在し、一意制約は`UNIQUE(transfer_id, side)`の複合 [FR-D5, NFR-1, ADR-0008] |
| outbox_events | id, event_type, payload (JSONB), status, retry_count, next_attempt_at, created_at, processed_at | Outbox。`status`はpending/processing/done/failed [ADR-0009, NFR-3] |
| refund_attempts | id, payment_id, seq, amount_jpy, reason, actor, status (reserved/processing/succeeded/failed), stripe_refund_id (UNIQUE), stripe_status, stripe_observed_at, created_at, updated_at | 返金の試行。Stripeを呼ぶ前にreservedで記録する。記帳するのはsucceededの間だけ。`UNIQUE(payment_id, seq)`と、reservedとprocessingの試行を決済ごとに探す部分索引を持つ。新しい試行は決済の行のロックと未確定の試行の確認で1つに絞る（4.5） [FR-B1, FR-C2, ADR-0020] |
| webhook_events | stripe_event_id (UNIQUE), event_type, payload (JSONB), status, received_at, processed_at | Webhook受信記録。UNIQUE制約が再配信の冪等化 [FR-B2] |
| admin_users / admin_sessions / audit_logs | メール、Argon2idハッシュ／セッション／操作者・操作内容・対象・日時 | 認証と監査 [FR-D3, FR-D5, ADR-0014] |

勘定科目（`ledger_entries.account`）は3つの最小セットです。`psp_receivable`（PSP未収金）、`sales`（売上）、`refunds`（返金）。手数料と入金（PSPからの実払出）の科目は、記帳の情報源となるStripeのBalance Transaction APIを扱う第3段階の対帳導入時に追加します（ADR-0008）。`transfer_id`は`{payment_id}:{イベント種別}:{連番}`の決定的導出とし、イベント種別は`capture`、`refund`、`refund_reversal`（記帳済みの返金の取り消し）の3つです。返金と取り消しの連番はその決済の返金勘定の借方と貸方の行数に1を足した値です。Outboxリトライの再実行では同じ値が導出されて`ON CONFLICT DO NOTHING`により二重記帳を防ぎます。台帳の不変条件「`transfer_id`単位で借方合計=貸方合計」はCIとテストの検証クエリで常時確認します（NFR-1）。

一覧検索（FR-C1、NFR-4）のために`payments(state, created_at)`、`payment_transitions(payment_id, created_at)`、`outbox_events(status, next_attempt_at)`、`webhook_events(received_at)`へインデックスを張ります。性能はシード1万件で実測します（7章）。

初期管理者は起動時に`ADMIN_EMAIL`の`admin_users`行が存在しない場合にだけ`ADMIN_INITIAL_PASSWORD`で作成します。行が無いのにパスワードが未設定のときと作成に失敗したときは、起動を止めて再起動で作成をやり直す仕組みです。複数のタスクが同時に作っても一意制約で1行になるので、どのタスクも起動できます。作成後は`ADMIN_INITIAL_PASSWORD`を削除してかまいません（FR-D3）。ただし同梱のTerraformでは変数`admin_initial_password`が必須で、タスク定義が常に参照するので、作成後も値を残します。

## 4. 処理フロー

### 4.1 決済実行（FR-A1〜A4）

1. 購入者が最終確認画面（特商法6項目表示、FR-D2）で購入を確定します。`STRIPE_WEBHOOK_SECRET`が同梱のTerraformの例の値（`whsec_replace_me`）のままの間は、Webhookを検証できず承認を記録できないので、購入を始めずに`checkout-unavailable`（503）を返します。例の値は公開されているので、この間はWebhookも同じ503で断り、例の値で署名した偽の通知を受け付けません。Stripeに送信先を登録する前の環境が、この状態で起動します。
2. API層が冪等性キーを発行し`idempotency_keys`へINSERTし、同一トランザクションで`payments`をcreatedでINSERTしてコミットします。一意制約違反なら保存済み応答（`response_snapshot`）を返して終了し、未確定（`response_snapshot`がNULL）なら「処理中」の409を返します（5章）。
3. API層が同一リクエスト内でStripe PaymentIntent作成をCircuit Breaker経由・派生キー`{key}:create`付きで同期呼び出しし、得たPaymentIntent IDを`payments`へ、決済IDと状態を`response_snapshot`へ保存します。`client_secret`はStripeが保存しないよう求めているので保存せず、決済確認ページ（`/pay/{id}`）が表示のたびにPaymentIntent IDでStripeから取り直してブラウザへ渡します。3DS確認（FR-A3）にはこの`client_secret`が必須です。タイムアウト時は同一派生キーで再送し、結果のみを取得します。
4. Circuit Breakerがopenの場合と、half_openで試行が走っている間は、Stripeを呼ばずに`psp-unavailable`（503、5章）を返します。BreakerがclosedのままStripe呼び出しが失敗した場合は`internal`（500、再試行可）を返します。どちらの場合も予約した冪等性キーには応答が残らないので、同じフォームを送り直すとキーの有効期限まで`idempotency-in-progress`（409）になります。購入者は購入ページを開き直し、新しいキーで再試行します。`payments`行はcreatedのまま残り、`checkout_expiry_minutes`経過でhousekeepingが失効させます。
5. ブラウザはStripeのトークン化フォームで3DS認証を含む確認を完了します。
6. 結果はWebhook（2.1.1の対応表）で受信し、状態遷移と台帳記帳をOutbox経由で行います。Webhook受信後の後続処理（状態遷移、台帳記帳、SSE配信）が非同期・リトライ可能な部分です。

PaymentIntent作成を同期にするのは、決済確認ページが`client_secret`を取り直すためのPaymentIntent IDがチェックアウト継続の前提だからです。キャプチャと返金のAPI呼び出しも管理者応答に結果を返すため同期です（キャプチャはFR-A2の管理画面操作、返金は4.5節、判断はADR-0018）。Webhook受信後の後続処理はOutbox経由の非同期で、Stripe障害からの復旧後に自動で追いつきます（NFR-2）。

### 4.2 Webhook受信（FR-B2）

1. 生ボディで署名を検証します。不正は400です。署名を確かめる前に読むので、本文は1MiBまでとし、超えたら400を返します。
2. `webhook_events`へのINSERTとOutboxへの処理イベント追記を同一DBトランザクションで行い、即時200を返します。重い処理はここで行いません。片方だけ成功して残ると、再配信が重複扱いで200を返しイベントが失われるため、原子性が必須です。
3. `stripe_event_id`の一意制約違反（再配信）はロールバックして200を返します。
4. リレーワーカーが状態遷移と台帳記帳を実行し、`webhook_events`の状態を`processed`か`failed`に更新します。トランザクションのコミット後に、SSEで管理画面へ更新を通知します。1件のWebhookが複数の遷移に対応する場合（2.1.1の対応表で自動キャプチャ時の`payment_intent.succeeded`がAuthorizeSucceededとCaptureに展開される場合）は、リレーワーカーが遷移イベント列を導出し、同一DBトランザクションで遷移テーブルを順に通して適用します。

### 4.3 Outboxリレー（ADR-0009、NFR-3）

`SELECT ... FOR UPDATE SKIP LOCKED`で`pending`かつ`next_attempt_at <= now()`のイベントを取得し、実行します。失敗時は`retry_count`をインクリメントし、`2^(retry_count-1)`分（1分、2分、4分、8分、16分）の指数バックオフで`next_attempt_at`を更新します。6回目の失敗で`failed`とし、管理画面に表示します（FR-C3）。初回を含む試行は最大6回で、再スケジュールは5回です（32分のバックオフには到達しません）。ただしStripeの障害や通信の失敗のように時間を置けば解消する失敗は、`retry_count`を増やさずに同じバックオフで後へ回します。StripeのAPIキーの失効や権限の不足（401、403）も、キーを直せば解消するので同じく後へ回し、その間は警告のログを出します。Stripeの障害が長引いても、イベントを`failed`にして反映できなくならないようにするためです。トランザクションの前の準備（4.5の手順7）は1件90秒で打ち切り、同じく後へ回します。各イベントの処理はセーブポイントの中で行うので、1件のSQLが失敗しても同じバッチの残りは処理できます。処理は消費側冪等（NFR-3）を前提とし、台帳記帳は決定的に導出した`transfer_id`と`UNIQUE(transfer_id, side)`制約への`ON CONFLICT DO NOTHING`で二重記帳を防ぎます（3章）。

Webhookの順序逆転で遷移テーブル違反になった場合、対象`payments`が非終端状態なら一時的な順序問題とみなして通常のリトライへ回し、終端状態なら恒久的な不正として`failed`に記録します。この判定規則により、順序逆転の自己回復と真の不正遷移の検出を両立します。

### 4.4 定期ジョブ（internal/housekeeping）

1分間隔で次の3つを実行します。(1)`created`のまま`checkout_expiry_minutes`を過ぎた取引の失効とPaymentIntentキャンセル、(2)`authorized`のまま`auth_expiry_days`を過ぎた取引の失効、(3)`expires_at`を過ぎた`idempotency_keys`行の削除（ADR-0007）。(1)(2)はExpireイベントとして遷移テーブルを通します。

### 4.5 返金（FR-B1、FR-C2）

1. 管理者が決済詳細画面の返金フォームで金額・理由を入力し、確認ダイアログで確定します（CSRFトークン必須、NFR-5）。
2. 決済の行をロック（`SELECT … FOR UPDATE`）し、確定していない返金の試行（`refund_attempts`のreservedかprocessing）を調べます。作成から10分たっていないreservedの試行があれば、Stripeへの送信が続いている可能性があるので`idempotency-in-progress`（409）を返します。stripe-goは1回80秒のHTTPタイムアウトで既定2回まで再試行し、その間に最大5秒待つので、1回の送信は最長で約250秒続きます。10分はそれより十分に長くとった値です。それ以外の確定していない試行があれば、手順6で確定してから進みます。
3. 状態が返金を許すか、画面を開いた時点の返金累計（フォームの`refunded_jpy`）が今と同じか、金額が残額以内かを確かめます。返金累計が異なれば、画面が古いので`invalid-transition`（409）で止めます。通れば返金連番を決め、試行をreservedで記録してコミットします。返金連番はその決済の試行の最大の連番に1を足した値で、台帳の連番とは別に数えます。失敗した試行も数えるので、同じ派生キーを別の試行に使いません。新しい試行は確定していない試行がないときだけ記録するので、同じ画面から続けて送った2つ目の返金は手順2で止まります。ただし記帳済みの返金がStripeで処理中に戻ると（手順5）、確定していない試行が一時的に2つになります。このときも新しい返金は手順2で止まります。
4. 派生キー`{payment_id}:refund:{返金連番}`（ADR-0007）を付け、試行IDをメタデータ`kessai_refund_attempt_id`に入れて、Stripeの返金APIを同期呼び出しします。Stripeが返金を作らなかったと分かるときは、試行を失敗にします。Circuit Breakerがopenのときは`psp-unavailable`（503）、Stripeが409と429以外の4xxで断ったときは`psp-rejected`（422）を返します。5xx、通信の失敗、409、429、冪等キーの不一致では、Stripeが返金を作ったかどうか分かりません。409と429は、stripe-goが再試行する前の送信が処理済みのことがあるためです。このときは試行をreservedのまま残し、`internal`（500）で、10分ほど後にもう一度返金を送るよう求めます。次の送信が手順6で結果を確定します。応答があれば、返金のstatusで手順5のとおり試行を確定します。応答を受けた後にDBへの記録が失敗したときも、試行はreservedのまま残り、同じ案内を返します。
5. 試行の確定は決済と試行の行をロックした1つのDBトランザクションで行います。返金のstatusが`succeeded`なら試行をsucceededにして記帳します。記帳は台帳（refunds勘定、`transfer_id`は3章の台帳の連番で導出）、`refunded_jpy`加算、遷移テーブルによる状態遷移（`RefundPartial`/`RefundFull`）、監査ログ（`refund`、試行IDとStripeの返金IDを含む）です。`pending`と`requires_action`は、Stripeが受け付けたがまだ顧客に返金されていない状態なので、試行をprocessingにして記帳しません。画面には「Stripeで処理中（未記帳）」と出し、その決済の次の返金は`idempotency-in-progress`（409）で止めます。Stripeは残高不足の返金を最長45日保留するので、その間は次の返金を受け付けません。`failed`と`canceled`は試行を失敗にし、`psp-rejected`（422）を返します。返金IDがあってstatusが空の返金は、Stripeの文書でstatusがnullになりうるので、processingとして扱います。succeededの試行が`succeeded`以外に変わったときは、逆仕訳（`{payment_id}:refund_reversal:{連番}`、借方PSP未収金・貸方返金）、`refunded_jpy`減算、状態遷移（`RefundRevertPartial`/`RefundRevertAll`）、監査ログ（`refund_reversal`、操作者は`stripe`）で記帳を取り消します。失敗にした試行は終わりの状態で、後から届いた古いイベントでも変えません。ただし手順6で一覧になかったために返金IDの無いまま失敗にした試行は、送信が照合より遅れてStripeに届いた場合に備え、試行IDの合う実在の返金が見つかればそのstatusで確定し直します。確定にはStripeを読み始める前のDBの時刻を添え、試行に記録した時刻より前に読み始めたstatusは古いので反映しません。作成の応答は作成時点のstatusで、冪等キーの再試行にもStripeは最初の応答を返します。そのため、先に届いたWebhookの記帳を後から届いた作成の応答が取り消さないようにしています。また返金のPaymentIntentと金額が試行と合わないときは、メタデータの試行IDが一致しても確定せずにエラーにします。
6. 確定していない試行はStripeの今の状態と照合して確定します。Stripeの返金IDが分かっていればその返金を取り直します。分からなければPaymentIntentの返金一覧をすべてのページ分読み、メタデータの試行IDで探します。一覧になければStripeは返金を作っていないので、試行を失敗にします。照合の結果がsucceededなら、画面の返金累計が古くなったので今の要求は`invalid-transition`（409）で止めます。processingなら`idempotency-in-progress`（409）で止め、失敗なら今の要求を手順3から続けます。照合は試行IDで行うので、Stripeが冪等キーを消した後（少なくとも24時間後）でも、Stripe成功後にDB反映が失敗した返金を二重に送りません。
7. 返金の作成とstatusの変化は、`refund.created`、`refund.updated`、`refund.failed`のWebhook（2.1.1）でも反映します。応答を受け取れずにreservedで残った試行も、`refund.created`で確定します。Outboxのリレーワーカーが、トランザクションを開く前にStripeから返金を取り直し、リレーのトランザクションの中で手順5のとおり確定します。同じバッチの前のイベントが決済の行をロックしていても、同じトランザクションなので待ち合いません。取り直しに失敗したときはOutboxの再試行に回し、Stripeの障害、通信の失敗、APIキーの誤りは再試行の回数に数えません（4.3）。Webhookが届かなかったときも、確定していない試行は次にその決済を返金するときに手順6で確定します。記帳済みの返金の取り消しはWebhookだけで行います。受信側は署名を確かめて保存した時点で200を返すので、本番環境のStripeが届かなかった配信を最長3日間再送する仕組みは、受信できなかった通知だけを補います。
8. キャプチャは試行を記録しません。Stripe成功後にDB反映が失敗しても、Stripeが送る`payment_intent.succeeded`のWebhookで遷移と台帳が記録されます（4.3、台帳は同じ`transfer_id`）。1つのPaymentIntentはStripeで1回しかキャプチャできないので、操作し直しても二重に請求されません（ADR-0020）。

## 5. エラー設計（ADR-0012）

JSON APIのエラーは`application/problem+json`で返します。type URIカタログは次のとおりです。

| type | status | 意味 | retryable |
|---|---|---|---|
| /problems/idempotency-conflict | 409 | 同一冪等性キーで異なるリクエスト本文 | false |
| /problems/idempotency-in-progress | 409 | 同一冪等性キーの先行リクエストが処理中、または同じ決済の返金が送信中かStripeで処理中（4.5） | true |
| /problems/invalid-transition | 409 | 遷移テーブルにない状態遷移の要求 | false |
| /problems/refund-exceeds-amount | 422 | 返金累計が取引金額を超過 | false |
| /problems/psp-unavailable | 503 | Circuit Breakerがopen、またはhalf_openで試行中 | true |
| /problems/psp-rejected | 422 | Stripeが操作を断った（4xx）、または返金を失敗にした。理由はStripeのダッシュボードで確かめる | false |
| /problems/checkout-unavailable | 503 | Webhookの署名シークレットが例の値のままで、購入とWebhookを受け付けていない | true |
| /problems/validation | 400 | 入力検証エラー | false |
| /problems/rate-limited | 429 | ログイン試行、またはStripeを呼ぶ公開ルートのレート制限超過 | true |
| /problems/unauthorized | 401 | 未認証 | false |
| /problems/internal | 500 | 分類できない内部エラー（Breakerがclosedのまま失敗したStripe呼び出しを含む） | true |

`detail`には内部情報（SQL、スタックトレース、Stripeの生エラー）を含めません。管理画面の返金とキャプチャは、htmxからの要求にもこの形式で返し、画面のスクリプトが`detail`を表示します。

## 6. セキュリティ設計（FR-D1・D3・D4、NFR-5）

- 決済ページはCSP（`script-src`をStripeドメインと自ドメインに限定）を設定します。Stripe.jsは同じURLのまま修正が配信されるので、`integrity`は付けません。htmxは自ドメインから配信します。
- 全POSTフォームにCSRFトークンを埋め込みます。セッションCookieはHttpOnly・Secure・SameSite=Laxです。
- ログイン試行はアカウント単位・IP単位でレート制限します。既定値はアカウント単位で15分間に5回、IP単位で15分間に20回までとし、成功した試行も数えます。各単位の上限で拒んだ試行は、その単位では数えません。アカウント単位で拒んだ試行は、IP単位では数えます。超過は429を返します。
- Stripeを呼ぶ公開ルート（`POST /checkout`と`GET /pay/{payment_id}`）は、送信元IPごとに1分間に30回までとし、超過は429を返します。未認証の連打でStripeのレート制限に当たり、ほかの購入者や管理画面の操作まで止まるのを防ぐためです。送信元IPは、信頼する中継が`X-Forwarded-For`に足した値を使います。中継の段数は`TRUSTED_PROXY_HOPS`で受け、ALBだけなら末尾、CloudFrontとALBの2段（AWS構成、ADR-0019）なら末尾から2番目です。中継を置かずに直接公開するときは0にし、`X-Forwarded-For`を読まずに接続元のアドレスを使います。
- ログにはカード情報が存在し得ない構成ですが、Stripeのレスポンスを生ログ出力しない方針を静的解析（ログ関数のラッパー経由強制）で担保します。
- シークレットは起動時検証し、欠落キー名のみをエラー表示します（FR-D4）。

## 7. テスト戦略との対応（NFR-6）

| 対象 | テスト | 対応する契約 |
|---|---|---|
| 状態遷移テーブル | 全セル（8状態×7イベントの許可・拒否両方）のユニットテスト | 2.1の表と1対1 |
| Circuit Breaker | 3状態×4イベントの全セルと閾値境界のユニットテスト | 2.2の表と1対1 |
| 冪等性 | 並行2リクエストの統合テスト（実PostgreSQL使用） | FR-A4の受け入れ条件 |
| 台帳不変条件 | 借方合計=貸方合計の検証クエリをテストとCIで実行 | NFR-1 |
| Webhook | 署名不正・再配信・順序逆転の統合テスト | FR-B2 |
| Outboxリレー | 二重実行・障害注入（Stripeモック停止）の統合テスト | NFR-2・NFR-3 |
| E2E | 購入→3DS→キャプチャ→返金の主要フロー（Playwright、Stripeテストカード） | FR-A1〜A3、FR-B1、FR-D2 |
| 管理画面E2E | 一覧の絞り込み、確認ダイアログを経た返金とキャプチャ、SSEによるイベントログ更新（Playwright、stripe-mock） | FR-C1〜C3 |
| 一覧性能 | シードデータ1万件での一覧表示応答時間の実測（1秒以内） | NFR-4、3章のインデックス設計 |

統合テストはDocker ComposeのPostgreSQLを使い、モックDBは使いません（実測原則）。Stripeはstripe-mockまたはサンドボックスを使い分けます。

## 8. 運用（ADR-0015）

- 起動は`make up`でPostgreSQLとstripe-mockを立ち上げてから`go run ./cmd/server`を実行します。Stripeのテストモードで確かめるときは、`stripe listen --events payment_intent.amount_capturable_updated,payment_intent.succeeded,payment_intent.payment_failed,payment_intent.canceled,refund.created,refund.updated,refund.failed --forward-to <HTTP_ADDR>/webhooks/stripe`でWebhookを転送します。
- 本番化する場合の差分はTLS終端、マネージドPostgreSQLとバックアップ、シークレットマネージャ、Webhookエンドポイントの公開URL化、レート制限の外部化です。本書の範囲では設計しません。

## 9. 第3段階拡張の実装パス（要件化前の設計メモ）

- CDCリレー: Outboxリレーのポーリングを、PostgreSQLのlogical replication（`wal2json`）による`outbox_events`のINSERT捕捉へ置き換えます。Composeにコンシューマを1つ追加するだけでアプリ側の変更が不要な点を学びます（ADR-0009）。
- 対帳: Stripeの入金明細（Balance Transaction API）と`ledger_entries`を日次で突き合わせ、差分をレポートします。
- サブスクリプション・インボイス・台帳可視化・決済手段追加は、要件定義書へFRを追加してから設計します。
