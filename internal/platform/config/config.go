// Package config は環境変数から設定を読み込み、必須項目の欠落をアプリ起動時に検出します（FR-D4）。
// エラーメッセージには値を含めず、欠落したキー名だけを表示します。
package config

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Config アプリの全設定を保持する不変値です。
type Config struct {
	DatabaseURL           string
	HTTPAddr              string
	LogLevel              string
	StripeSecretKey       string
	StripePublishableKey  string
	StripeWebhookSecret   string
	StripeMockURL         string
	CaptureMode           string // "manual" or "auto"
	CheckoutExpiryMinutes int
	AuthExpiryDays        int
	AdminEmail            string
	AdminInitialPassword  string // 初期作成後は削除可能
	SessionSigningKey     string
	TrustedProxyHops      int // X-Forwarded-Forに値を足す信頼した中継の段数。ALBだけなら1、CloudFrontとALBなら2、中継なしなら0
}

// 例のファイル（.env.example、deploy/terraform の tfvars の例と README）に載せた鍵。
// リポジトリを読めば誰でも分かるので、署名鍵に使うとセッションを偽造される。例を変えたらここも変える
var exampleSessionSigningKeys = []string{
	"change-me-to-a-random-string-of-32-or-more-chars",
	"generate-32bytes-random-string-here!!",
	"please-generate-32bytes-random-string!!",
}

// .env.example に載せた初期管理者パスワード。このまま起動すると、誰でも知っているパスワードの管理者が作られる
const exampleAdminInitialPassword = "please-change-me"

// terraformWebhookPlaceholder 同梱のTerraformの例の値。Stripeに送信先を登録する前の環境はこの値で起動する
const terraformWebhookPlaceholder = "whsec_replace_me"

// WebhookSecretPending 署名シークレットが例の値のままか。この間はWebhookを検証できないので購入を受け付けない
func (c Config) WebhookSecretPending() bool {
	return c.StripeWebhookSecret == terraformWebhookPlaceholder
}

// Load 環境変数から設定を読み込み、必須項目の欠落や不正値をまとめて返します。
// 値そのものはエラーに含めません。
func Load() (Config, error) {
	var missing []string
	var invalid []string

	get := func(key string, required bool) string {
		v := strings.TrimSpace(os.Getenv(key))
		if required && v == "" {
			missing = append(missing, key)
		}
		return v
	}

	getInt := func(key string, def, minimum int) int {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			return def
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < minimum {
			invalid = append(invalid, key)
			return def
		}
		return n
	}

	cfg := Config{
		DatabaseURL:           get("DATABASE_URL", true),
		HTTPAddr:              firstNonEmpty(get("HTTP_ADDR", false), "127.0.0.1:8080"),
		LogLevel:              firstNonEmpty(get("LOG_LEVEL", false), "info"),
		StripeSecretKey:       get("STRIPE_SECRET_KEY", true),
		StripePublishableKey:  get("STRIPE_PUBLISHABLE_KEY", true),
		StripeWebhookSecret:   get("STRIPE_WEBHOOK_SECRET", true),
		StripeMockURL:         get("STRIPE_MOCK_URL", false),
		CaptureMode:           firstNonEmpty(get("CAPTURE_MODE", false), "manual"),
		CheckoutExpiryMinutes: getInt("CHECKOUT_EXPIRY_MINUTES", 60, 1),
		AuthExpiryDays:        getInt("AUTH_EXPIRY_DAYS", 21, 1),
		AdminEmail:            get("ADMIN_EMAIL", true),
		AdminInitialPassword:  get("ADMIN_INITIAL_PASSWORD", false), // 初期作成時のみ必須
		SessionSigningKey:     get("SESSION_SIGNING_KEY", true),
		TrustedProxyHops:      getInt("TRUSTED_PROXY_HOPS", 1, 0),
	}

	invalid = append(invalid, invalidValues(cfg)...)
	if len(missing) > 0 || len(invalid) > 0 {
		return Config{}, loadError(missing, invalid)
	}
	return cfg, nil
}

// invalidValues 読み込んだ値のうち、形式は正しいが使ってはいけない値の項目名を返します。
func invalidValues(cfg Config) []string {
	var invalid []string
	if cfg.AdminInitialPassword == exampleAdminInitialPassword {
		invalid = append(invalid, "ADMIN_INITIAL_PASSWORD(例の値のまま)")
	}
	if cfg.CaptureMode != "manual" && cfg.CaptureMode != "auto" {
		invalid = append(invalid, "CAPTURE_MODE")
	}
	switch {
	case len(cfg.SessionSigningKey) < 32:
		invalid = append(invalid, "SESSION_SIGNING_KEY(32文字以上)")
	case slices.Contains(exampleSessionSigningKeys, cfg.SessionSigningKey):
		invalid = append(invalid, "SESSION_SIGNING_KEY(例の値のまま。openssl rand -hex 32 で生成する)")
	}
	return invalid
}

func loadError(missing, invalid []string) error {
	var b strings.Builder
	b.WriteString("config: ")
	if len(missing) > 0 {
		fmt.Fprintf(&b, "必須欠落 [%s]", strings.Join(missing, ", "))
	}
	if len(invalid) > 0 {
		if len(missing) > 0 {
			b.WriteString(" / ")
		}
		fmt.Fprintf(&b, "不正値 [%s]", strings.Join(invalid, ", "))
	}
	return errors.New(b.String())
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
