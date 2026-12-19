# ADR-0019 AWS構成ではCloudFrontのHTTPSでブラウザへ配信する

## ステータス

Accepted（2026-12-19）

## コンテキスト

ADR-0014は管理画面のセッションCookieにSecureを付けると決めました。ブラウザはSecureのCookieをHTTPSの接続でしか送りません。ADR-0017の構成はALBにHTTPのリスナーしか持たないので、AWSに載せた環境では管理者がログインできず、管理画面とイベントログのSSEが使えませんでした。ECSのタスクには`ADMIN_INITIAL_PASSWORD`も渡っておらず、新しいDBでは最初の管理者が作られませんでした。

## 決定

ALBの前にCloudFrontを置き、ブラウザとStripeのWebhookはCloudFrontの既定のドメイン（`*.cloudfront.net`）にHTTPSでつなぎます。CloudFrontはキャッシュせず、Cookie、クエリ、Hostを含む全ヘッダをALBへHTTPで渡す設定です。ALBのセキュリティグループはCloudFrontのマネージドプレフィックスリスト（`com.amazonaws.global.cloudfront.origin-facing`）からの受信だけを許します。プレフィックスリストには他人のアカウントの配信も入るので、この配信は秘密の値を入れた`X-Origin-Verify`ヘッダを付けます。ALBのリスナーはこのヘッダが一致する要求だけをECSへ転送し、ほかは403で断ります。

CloudFrontとALBの2段が`X-Forwarded-For`に値を足すので、アプリは末尾から2番目を送信元IPアドレスとして回数制限の鍵にします。段数は`TRUSTED_PROXY_HOPS`で受け、ALBだけの構成とローカル環境の既定は1、AWS構成は2とします。

初期管理者のパスワードはTerraformの変数`admin_initial_password`（sensitive）で受け、Secrets Manager経由でタスクに渡します。

## 根拠

CloudFrontの既定のドメインには証明書が付いているので、独自ドメインもRoute 53のホストゾーンも要りません。学習用の構成を、ドメインを持たない読者でも手順どおりに動かせます。

送信元IPアドレスの段数を設定にしたのは、末尾の値だけを使うとCloudFrontのエッジのIPアドレスが鍵になるからです。同じエッジを通る購入者や管理者が1つの回数制限を共有し、1人の連打でほかの利用者まで429になります。

## 影響

TerraformにCloudFrontの配信、ALBのリスナールール、ヘッダの秘密の値が増えます。ALBのURLはブラウザから開けなくなるので、出力`app_url`のURLを使ってください。SSEは通知のない状態が60秒続くと、CloudFrontとALBが接続を切ります。ブラウザは再接続し、イベントログを取り直します。

他人の配信からALBへ届いた要求は、`X-Origin-Verify`の値を知らないのでリスナーで断られます。CloudFrontは独自ヘッダとして`X-Forwarded-For`を設定できる（[足せないヘッダの一覧](https://docs.aws.amazon.com/AmazonCloudFront/latest/DeveloperGuide/add-origin-custom-headers.html#add-origin-custom-headers-denylist)に入っていない）ため、この確認がないと送信元IPアドレスを偽った要求がアプリまで届きます。

## 検討した代替案

ACMの証明書と独自ドメインでALBにHTTPSのリスナーを足す案は、構成が1段少なくなります。ただし読者がドメインとホストゾーンを用意する必要があり、学習用の手順として前提が重くなるので採りませんでした。

AWS構成では管理画面を使わないと文書に書く案は、構成を変えずに済みます。ただしbookの手順で管理画面とSSEを確かめられなくなるので採りませんでした。
