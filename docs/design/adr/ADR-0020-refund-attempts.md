# ADR-0020 返金はStripeを呼ぶ前に試行として記録し、Stripeのstatusに合わせて記帳する

## ステータス

Accepted（2026-12-20）

## コンテキスト

管理画面の返金はStripeを同期で呼んだ後でDBへ記帳していました（ADR-0018）。この順序では次の3つの場合に台帳が実際と食い違うか、二重に返金されます。

- Stripeで返金が成立した直後にDBへの記帳が失敗すると、kessaiはその返金を知りません。手掛かりはStripeの冪等キーだけで、Stripeは少なくとも24時間たったキーを消します。キーが消えた後に管理者が操作し直すとStripeで2回目の返金になります。
- Stripeの返金のstatusには`pending`と`requires_action`があります。Stripeが受け付けたが、まだ顧客に返金されていない状態です。これを成功として記帳すると後で`failed`になったときに台帳と実際が食い違います。
- Stripeの公式の遷移表では`succeeded`の返金が後から`requires_action`に戻り、`failed`になる経路があります。テスト用カードにも成功の後に失敗する返金があります。

## 決定

返金はStripeを呼ぶ前に試行（`refund_attempts`）としてDBへ記録し、Stripeの返金のstatusに合わせて試行を確定します。

- 試行の状態はreserved（送信前または結果不明）、processing（Stripeで処理中）、succeeded（成功して記帳済み）、failed（終わりの状態）の4つです。新しい試行は確定していない試行（reservedとprocessing）がないときだけ記録します。ただし記帳済みの返金がStripeで処理中に戻ると、確定していない試行が一時的に2つになります。このときも新しい返金は409で止めます。
- Stripeへ送る返金には試行IDをメタデータ`kessai_refund_attempt_id`で付けます。冪等キーは試行の返金連番から導きます（ADR-0007）。
- 記帳するのはStripeのstatusが`succeeded`の間だけです。`pending`と`requires_action`の間は記帳せず、その決済の次の返金を409で止めます。記帳済みの返金が`succeeded`でなくなれば、逆仕訳（`refund_reversal`）、返金累計の減算、状態遷移（`RefundRevertPartial`/`RefundRevertAll`）で取り消します。`failed`と`canceled`は終わりの状態で、後から届いた古いイベントでも変えません。ただし一覧になかったために返金IDの無いまま失敗にした試行は、送信が遅れて届いた場合に備え、試行IDの合う実在の返金で確定し直します。
- 試行の確定は作成の応答、`refund.created`と`refund.updated`と`refund.failed`のWebhook、次の返金の操作の3か所で行います。どれも決済と試行の行をロックした同じ処理を通ります。Webhookは届く順が入れ替わるので、Stripeから返金を取り直した今のstatusを使います。
- 確定にはStripeを読み始める前のDBの時刻を添え、試行に記録した時刻より前に読み始めたstatusは反映しません。作成の応答は作成時点のstatusなので、先に届いたWebhookの記帳を取り消さないようにするためです。返金のPaymentIntentと金額が試行と合わない返金は、試行IDが一致しても確定しません。
- 結果の分からないreservedの試行は、送信が続いている可能性がある10分の間は409で待たせます。その後はStripeの返金一覧をすべてのページ分読み、試行IDで照合します。一覧になければStripeは返金を作っていないので、試行を失敗にします。

## 根拠

Stripeを呼ぶ前に試行を残すので、DBへの記帳が失敗してもkessaiは返金を送ったことを知っています。照合は試行IDで行うので、冪等キーの期限にも、運用者がStripeと突き合わせる手作業にも頼りません。記帳をStripeの`succeeded`に合わせるので、台帳の返金勘定は顧客へ返金された額を表します。

処理中の返金がある間に次の返金を止めるのは、処理中の額を残額から引くか決められないためです。Stripeは残高不足のカードの返金を[最長45日保留する](https://docs.stripe.com/refunds)ので、その間は次の返金を受け付けません。管理者は決済詳細の「返金の試行」の欄で、処理中であることとStripeのstatusを確かめられます。

キャプチャは試行を記録しません。Stripe成功後にDB反映が失敗しても、Stripeが送る`payment_intent.succeeded`のWebhookで遷移と台帳が記録されます（同じ`transfer_id`なので二重に記帳しません）。1つのPaymentIntentはStripeで1回しかキャプチャできないので、操作し直しても二重に請求されません。この経路は`internal/payment/outboxhandler`の試験`TestOutboxHandler_PaymentIntentSucceeded_RecordsCaptureLostAfterAdminCapture`で確かめています。

## 影響

- 取り消しで`refunded`から`partially_refunded`か`captured`へ戻れるようになります（基本設計書2.1）。
- 購読するWebhookに`refund.created`と`refund.updated`と`refund.failed`が加わります。
- 次の返金の操作で確定していない試行を照合するときは、Stripeの返金の取得か一覧の取得を1回呼びます。
- 台帳の`transfer_id`は、返金が`{payment_id}:refund:{連番}`、取り消しが`{payment_id}:refund_reversal:{連番}`です。連番は返金勘定の借方と貸方の行数から決めるので、記帳と取り消しを繰り返しても重なりません。

## 検討した代替案

Stripeの返金一覧と台帳の差を運用者が手で突き合わせる案は、仕組みが増えません。ただし、24時間の後に操作し直す管理者がこの手順を知らなければ二重に返金されるので、採りませんでした。

`pending`も記帳し、失敗の通知で取り消す案は、処理中でも返金累計に出せます。ただし、顧客にまだ返金されていない額が台帳に入るので採りませんでした。
