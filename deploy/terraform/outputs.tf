output "app_url" {
  description = "ブラウザとStripeのWebhookが使うURL（CloudFrontのHTTPS）"
  value       = "https://${aws_cloudfront_distribution.app.domain_name}"
}

output "alb_dns" {
  description = "ALBのDNS名（セキュリティグループがCloudFrontからの受信だけを許すので、ブラウザからは開けない）"
  value       = aws_lb.app.dns_name
}

output "ecr_repository_name" {
  description = "ECRリポジトリ名（destroyの前にイメージを消すときに使う）"
  value       = aws_ecr_repository.app.name
}

output "ecr_repository_url" {
  description = "ECRリポジトリURL（docker push対象）"
  value       = aws_ecr_repository.app.repository_url
}

output "rds_endpoint" {
  description = "RDSエンドポイント（診断用途）"
  value       = aws_db_instance.postgres.address
}

output "secret_arn" {
  description = "Secrets Manager ARN"
  value       = aws_secretsmanager_secret.app.arn
}

output "cluster_name" {
  description = "ECSクラスタ名"
  value       = aws_ecs_cluster.main.name
}

output "service_name" {
  description = "ECSサービス名"
  value       = aws_ecs_service.app.name
}

output "db_identifier" {
  description = "RDSインスタンスの識別子"
  value       = aws_db_instance.postgres.identifier
}
