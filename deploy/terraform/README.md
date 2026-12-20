# kessai AWS Terraform デプロイ

## 構成

- CloudFront（ブラウザとStripeのWebhookはここのHTTPS `https://*.cloudfront.net` を使う。キャッシュはしない）
- VPC（`/16`、AZ×2、publicとprivateのサブネット各1組、NAT×1でコスト抑制）
- ALB（HTTPのみ、ヘルスチェック `GET /healthz`、CloudFrontからの受信だけを許可し、この配信が付ける秘密のヘッダがない要求は403で断る。直接の接続はセキュリティグループで届かない）
- ECS Fargate（`0.5vCPU/1GB`、desired_count=1、awsvpcネットワーク）
- ECR（scan_on_push、直近5世代保持）
- RDS PostgreSQL 18.7（`db.t4g.micro`、gp3 20GB、private配置、暗号化）
- Secrets Manager（DB URL/Stripeキー/セッションキー/初期管理者をまとめて保存、タスクに環境変数として注入）
- CloudWatch Logs（`/ecs/<app_name>-<environment>`、既定は`/ecs/kessai-dev`、14日保持）

## 変数

`terraform.tfvars` に少なくとも以下を設定してください。`session_signing_key` は `openssl rand -hex 32` で生成します。`admin_initial_password` は、`admin_email` の管理者がDBにいないときにその管理者を作るのに使い、推測されにくい値（`openssl rand -base64 18` など）にします。どちらも例の値のままではアプリが起動しません。`stripe_webhook_secret` は送信先を登録するまで分からないので、最初のapplyでは例の値（`whsec_replace_me`）のままにし、手順7で置き換えます。

stateはローカルの`terraform.tfstate`に書かれ、変数の秘密の値と、Terraformが作るDBのパスワード（DATABASE_URLを含む）とオリジン検証用のヘッダの値が平文で入ります。このファイルはコミットせず、共有するときは暗号化したリモートbackendを使ってください。

```hcl
stripe_secret_key      = "sk_test_xxxxx"
stripe_publishable_key = "pk_test_xxxxx"
stripe_webhook_secret  = "whsec_replace_me"
admin_email            = "admin@example.com"
admin_initial_password = "please-change-me"
session_signing_key    = "please-generate-32bytes-random-string!!"
```

## 手順

```bash
# 1. 初期化とプラン
terraform init
terraform validate
terraform plan -out=plan.tfplan

# 2. 適用（AWSリソースが作成される。料金発生）
terraform apply plan.tfplan

# 3. アプリのイメージを ECR へ push（terraform 出力の repository_url を使う）
aws ecr get-login-password --region ap-northeast-1 \
  | docker login --username AWS --password-stdin $(terraform output -raw ecr_repository_url)
docker build --platform linux/arm64 -t kessai:latest ../..
docker tag kessai:latest $(terraform output -raw ecr_repository_url):latest
docker push $(terraform output -raw ecr_repository_url):latest

# 4. ECS サービスの再デプロイ（新イメージを反映）
aws ecs update-service --cluster $(terraform output -raw cluster_name) --service $(terraform output -raw service_name) --force-new-deployment

# 5. 新しいタスクが起動し終えるのを待ってから動作確認する（マイグレーションはアプリの起動時に当たる）
aws ecs wait services-stable --cluster $(terraform output -raw cluster_name) --services $(terraform output -raw service_name)
curl -w "\ntime=%{time_total}s\n" $(terraform output -raw app_url)/healthz

# 6. StripeのWebhookの送信先を登録する。購読するイベントは payment_intent.amount_capturable_updated、
#    payment_intent.succeeded、payment_intent.payment_failed、payment_intent.canceled、refund.created、refund.updated、refund.failed
echo "$(terraform output -raw app_url)/webhooks/stripe"

# 7. 登録した送信先の署名シークレット（whsec_...）を terraform.tfvars の stripe_webhook_secret に書き、反映する
terraform apply
aws ecs update-service --cluster $(terraform output -raw cluster_name) --service $(terraform output -raw service_name) --force-new-deployment
```

署名シークレットはStripeが送信先ごとに発行するので、送信先を登録するまで分かりません。applyの後に再デプロイが要るのは、タスクが起動時にSecrets Managerから値を読み、再デプロイしないと古い値で署名を検証してWebhookを拒否するためです。

管理画面は `$(terraform output -raw app_url)/admin/login` からログインします。`admin_email` の管理者がDBにいなかった場合は、起動時にその管理者が作られるので `admin_initial_password` でログインします。すでにいた場合はパスワードを更新しないので、それまでのパスワードを使ってください。`admin_initial_password` は必須の変数で、タスク定義が常に参照するので、管理者を作った後も `terraform.tfvars` から消さないでください。値を変えても既存の管理者のパスワードは変わらず、stateには今の値が平文で残り、以前の値も `terraform.tfstate.backup` に残ります。セッションのCookieにはSecureが付くので、HTTPSのCloudFrontを通す必要があります。ALBのURLへ直接つないだ場合は、セキュリティグループが受け付けないので応答がありません。

アプリはX-Forwarded-Forの末尾から2番目（CloudFrontが足した利用者のIPアドレス）を回数制限の鍵にします（タスク定義の `TRUSTED_PROXY_HOPS=2`）。

新しく作った環境では手順7で署名シークレットを反映するまで `stripe_webhook_secret` が例の値（`whsec_replace_me`）のままです。Webhookを検証できず承認を記録できないので、この間のアプリは購入を始めずに503（`checkout-unavailable`）を返し、Webhookも同じ503で断ります。起動時には警告のログを出します。

ECSのサービスは[デプロイのサーキットブレーカー](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/deployment-circuit-breaker.html)を使います。これは起動に失敗し続けるデプロイを止め、直近の完了したデプロイへ戻す仕組みです。初回のデプロイには戻る先がなく、サービスのデプロイは `FAILED` で止まるだけです。そのときはCloudWatch Logsでタスクが止まった理由を確かめ、直してからもう一度デプロイしてください。

```bash
aws ecs describe-services --cluster "$(terraform output -raw cluster_name)" --services "$(terraform output -raw service_name)" \
  --query 'services[0].deployments[0].rolloutState'
```

## 撤退

ECRリポジトリは既定ではイメージが残っていると削除しないので、先にイメージを消してから `terraform destroy` を実行します。1回に消せるのは100件までなので、空になるまで繰り返します。削除の権限が無いなどで削除に失敗したら、繰り返しを止めて `terraform destroy` に進みません。

```bash
REPO=$(terraform output -raw ecr_repository_name)
(
  while IDS=$(aws ecr list-images --repository-name "$REPO" --max-items 100 --query 'imageIds' --output json) && [ "$IDS" != "[]" ]; do
    aws ecr batch-delete-image --repository-name "$REPO" --image-ids "$IDS" > /dev/null || exit 1
  done
) && terraform destroy
```

イメージごと消してよい使い方なら、`terraform.tfvars` に `ecr_force_delete = true` を書いて反映しておくと、`terraform destroy` だけで消えます。

課金対象: ALB、NAT Gateway、RDSインスタンス、CloudWatch Logsが主。CloudFrontは転送量とリクエスト数で課金されます（[料金](https://aws.amazon.com/cloudfront/pricing/)）。学習用途では常時起動を避け、使わないときは `terraform destroy` を推奨します。
