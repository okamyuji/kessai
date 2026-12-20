# ブラウザにはCloudFrontのHTTPS（*.cloudfront.net）で配信します。
# 管理画面のセッションCookieはSecureなので、HTTPだけのALBへ直接つなぐとログインできません。
# ALBへはHTTPで中継し、ALBはCloudFrontからの受信だけを許します（network.tf）。
# 他人のCloudFrontの配信もプレフィックスリストに入るので、この配信だけが知るヘッダをALBのリスナールールで確かめます（alb.tf）。

resource "random_password" "origin_verify" {
  length  = 48
  special = false
}

data "aws_cloudfront_cache_policy" "disabled" {
  name = "Managed-CachingDisabled"
}

# Cookie、クエリ、Hostを含む全ヘッダをALBへ渡す
data "aws_cloudfront_origin_request_policy" "all_viewer" {
  name = "Managed-AllViewer"
}

resource "aws_cloudfront_distribution" "app" {
  enabled     = true
  comment     = "${var.app_name}-${var.environment}"
  price_class = "PriceClass_200"

  origin {
    origin_id   = "alb"
    domain_name = aws_lb.app.dns_name

    custom_header {
      name  = "X-Origin-Verify"
      value = random_password.origin_verify.result
    }

    custom_origin_config {
      http_port              = 80
      https_port             = 443
      origin_protocol_policy = "http-only"
      origin_ssl_protocols   = ["TLSv1.2"]
      # SSEは通知がない間も接続を保つ。ALBのidle_timeoutと揃え、切れたらブラウザが再接続して取り直す
      origin_read_timeout      = 60
      origin_keepalive_timeout = 60
    }
  }

  default_cache_behavior {
    target_origin_id         = "alb"
    viewer_protocol_policy   = "redirect-to-https"
    allowed_methods          = ["GET", "HEAD", "OPTIONS", "PUT", "POST", "PATCH", "DELETE"]
    cached_methods           = ["GET", "HEAD"]
    cache_policy_id          = data.aws_cloudfront_cache_policy.disabled.id
    origin_request_policy_id = data.aws_cloudfront_origin_request_policy.all_viewer.id
  }

  restrictions {
    geo_restriction {
      restriction_type = "none"
    }
  }

  viewer_certificate {
    cloudfront_default_certificate = true
  }
}
