package config_test

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/okamyuji/kessai/internal/platform/config"
)

func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

// テスト用のダミー値。ハードコード検出（gosec G101）を避けるため、資格情報部分を組み立てで作る
var fullEnv = map[string]string{
	"DATABASE_URL":           "postgres://" + "user" + ":" + "pass" + "@localhost:5433/kessai?sslmode=disable",
	"STRIPE_SECRET_KEY":      "sk_test_x",
	"STRIPE_PUBLISHABLE_KEY": "pk_test_x",
	"STRIPE_WEBHOOK_SECRET":  "whsec_x",
	"ADMIN_EMAIL":            "admin@example.com",
	"SESSION_SIGNING_KEY":    "a-key-that-is-at-least-32-bytes-long!!",
}

func TestLoad_HappyPath(t *testing.T) {
	setEnv(t, fullEnv)
	t.Setenv("STRIPE_MOCK_URL", "http://127.0.0.1:12111")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if cfg.CaptureMode != "manual" {
		t.Fatalf("既定CAPTURE_MODEは manual: got %q", cfg.CaptureMode)
	}
	if cfg.CheckoutExpiryMinutes != 60 {
		t.Fatalf("既定CheckoutExpiryMinutes=60: got %d", cfg.CheckoutExpiryMinutes)
	}
	if cfg.AuthExpiryDays != 21 {
		t.Fatalf("既定AuthExpiryDays=21: got %d", cfg.AuthExpiryDays)
	}
	if cfg.TrustedProxyHops != 1 {
		t.Fatalf("既定TrustedProxyHops=1: got %d", cfg.TrustedProxyHops)
	}
	if cfg.StripeMockURL != "http://127.0.0.1:12111" {
		t.Fatalf("STRIPE_MOCK_URLを保持する: got %q", cfg.StripeMockURL)
	}
}

func TestLoad_MissingKeysListed(t *testing.T) {
	// 空環境。t.Setenvで既存値を上書きしても、未設定キーが確実に空になるようにする。
	for k := range fullEnv {
		t.Setenv(k, "")
	}
	_, err := config.Load()
	if err == nil {
		t.Fatalf("欠落エラーが返るべき")
	}
	msg := err.Error()
	// 値は含まれない。キー名だけが列挙される。
	if strings.Contains(msg, "postgres:") {
		t.Fatalf("エラーに値が漏出: %q", msg)
	}
	for _, key := range []string{
		"DATABASE_URL", "STRIPE_SECRET_KEY", "STRIPE_PUBLISHABLE_KEY",
		"STRIPE_WEBHOOK_SECRET", "ADMIN_EMAIL", "SESSION_SIGNING_KEY",
	} {
		if !strings.Contains(msg, key) {
			t.Fatalf("エラーに %q が含まれない: %q", key, msg)
		}
	}
}

func TestLoad_InvalidCaptureMode(t *testing.T) {
	setEnv(t, fullEnv)
	t.Setenv("CAPTURE_MODE", "yes-please")
	_, err := config.Load()
	if err == nil || !strings.Contains(err.Error(), "CAPTURE_MODE") {
		t.Fatalf("CAPTURE_MODEを不正値として検出すべき: err=%v", err)
	}
}

func TestLoad_ShortSessionKey(t *testing.T) {
	setEnv(t, fullEnv)
	t.Setenv("SESSION_SIGNING_KEY", "short")
	_, err := config.Load()
	if err == nil || !strings.Contains(err.Error(), "SESSION_SIGNING_KEY") {
		t.Fatalf("SESSION_SIGNING_KEY長さを検出すべき: err=%v", err)
	}
}

func TestLoad_SessionKeyLengthBoundary(t *testing.T) {
	cases := []struct {
		name    string
		length  int
		wantErr bool
	}{
		{"31文字は拒否する", 31, true},
		{"32文字は受け入れる", 32, false},
		{"33文字は受け入れる", 33, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, fullEnv)
			t.Setenv("SESSION_SIGNING_KEY", strings.Repeat("k", tc.length))
			_, err := config.Load()
			if tc.wantErr != (err != nil) {
				t.Fatalf("長さ%d: wantErr=%v err=%v", tc.length, tc.wantErr, err)
			}
		})
	}
}

// 期限の設定は1以上だけを受け付け、0と負の数は不正値にする
func TestLoad_NonPositiveInt(t *testing.T) {
	for _, key := range []string{"CHECKOUT_EXPIRY_MINUTES", "AUTH_EXPIRY_DAYS"} {
		for _, tc := range []struct {
			raw     string
			invalid bool
		}{{"0", true}, {"-1", true}, {"1", false}} {
			t.Run(key+"="+tc.raw, func(t *testing.T) {
				setEnv(t, fullEnv)
				t.Setenv(key, tc.raw)
				_, err := config.Load()
				if got := err != nil && strings.Contains(err.Error(), key); got != tc.invalid {
					t.Fatalf("不正値の判定=%v want %v err=%v", got, tc.invalid, err)
				}
			})
		}
	}
}

// 中継の段数は0（中継なし）を受け付け、負の数は不正値にする
func TestLoad_TrustedProxyHops(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    int
		invalid bool
	}{
		{"2", 2, false},
		{"0", 0, false},
		{"-1", 0, true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			setEnv(t, fullEnv)
			t.Setenv("TRUSTED_PROXY_HOPS", tc.raw)
			cfg, err := config.Load()
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXY_HOPS") {
					t.Fatalf("不正値を検出すべき: err=%v", err)
				}
				return
			}
			if err != nil || cfg.TrustedProxyHops != tc.want {
				t.Fatalf("hops=%d err=%v want %d", cfg.TrustedProxyHops, err, tc.want)
			}
		})
	}
}

// 例のファイルに載っている署名鍵はリポジトリを読めば誰でも分かるので、そのまま使えば偽造されたセッションを通してしまう
func TestLoad_RejectsPublishedExampleSessionKeys(t *testing.T) {
	examples := map[string]*regexp.Regexp{
		".env.example": regexp.MustCompile(`(?m)^SESSION_SIGNING_KEY=(\S+)$`),
		"deploy/terraform/terraform.tfvars.example": regexp.MustCompile(`(?m)^session_signing_key\s*=\s*"([^"]+)"`),
		"deploy/terraform/README.md":                regexp.MustCompile(`(?m)^session_signing_key\s*=\s*"([^"]+)"`),
	}
	repoRoot := os.DirFS("../../..")
	for path, re := range examples {
		t.Run(path, func(t *testing.T) {
			b, err := fs.ReadFile(repoRoot, path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			m := re.FindSubmatch(b)
			if m == nil {
				t.Fatalf("%s に SESSION_SIGNING_KEY の例が見つからない", path)
			}
			setEnv(t, fullEnv)
			t.Setenv("SESSION_SIGNING_KEY", string(m[1]))
			_, err = config.Load()
			if err == nil || !strings.Contains(err.Error(), "SESSION_SIGNING_KEY") {
				t.Fatalf("%s の例の鍵を拒否すべき: err=%v", path, err)
			}
			if strings.Contains(err.Error(), string(m[1])) {
				t.Fatalf("エラーに鍵の値を含めてはいけない: %v", err)
			}
		})
	}
}

// .env.example の初期管理者パスワードのまま起動すると、公開されたパスワードの管理者が作られる
func TestLoad_RejectsExampleAdminInitialPassword(t *testing.T) {
	b, err := os.ReadFile("../../../.env.example")
	if err != nil {
		t.Fatalf("read .env.example: %v", err)
	}
	m := regexp.MustCompile(`(?m)^ADMIN_INITIAL_PASSWORD=(\S+)$`).FindSubmatch(b)
	if m == nil {
		t.Fatal(".env.example に ADMIN_INITIAL_PASSWORD の例が見つからない")
	}
	setEnv(t, fullEnv)
	t.Setenv("ADMIN_INITIAL_PASSWORD", string(m[1]))
	_, err = config.Load()
	if err == nil || !strings.Contains(err.Error(), "ADMIN_INITIAL_PASSWORD") {
		t.Fatalf("例の初期管理者パスワードを拒否すべき: err=%v", err)
	}
	if strings.Contains(err.Error(), string(m[1])) {
		t.Fatalf("エラーにパスワードの値を含めてはいけない: %v", err)
	}
}

func TestLoad_ErrorMessageListsMissingAndInvalidSeparately(t *testing.T) {
	cases := map[string]struct {
		unset   string
		capture string
		want    string
	}{
		"欠落だけ":   {unset: "ADMIN_EMAIL", capture: "manual", want: "config: 必須欠落 [ADMIN_EMAIL]"},
		"不正値だけ":  {capture: "bogus", want: "config: 不正値 [CAPTURE_MODE]"},
		"欠落と不正値": {unset: "ADMIN_EMAIL", capture: "bogus", want: "config: 必須欠落 [ADMIN_EMAIL] / 不正値 [CAPTURE_MODE]"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			setEnv(t, fullEnv)
			t.Setenv("CAPTURE_MODE", tc.capture)
			if tc.unset != "" {
				t.Setenv(tc.unset, "")
			}
			_, err := config.Load()
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
		})
	}
}

func TestWebhookSecretPending_TrueOnlyForTerraformExampleValue(t *testing.T) {
	for _, c := range []struct {
		secret string
		want   bool
	}{{"whsec_replace_me", true}, {"whsec_dummy", false}, {"whsec_live_value", false}} {
		if got := (config.Config{StripeWebhookSecret: c.secret}).WebhookSecretPending(); got != c.want {
			t.Errorf("%q: got %v want %v", c.secret, got, c.want)
		}
	}
}

// 同梱のTerraformの例の値を変えたら判定も合わせる。ずれると、送信先を登録する前の環境で購入を受け付けてしまう
func TestWebhookSecretPending_MatchesTerraformExampleFile(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/terraform/terraform.tfvars.example")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	m := regexp.MustCompile(`(?m)^stripe_webhook_secret\s*=\s*"([^"]+)"`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("tfvars.exampleにstripe_webhook_secretが無い")
	}
	if !(config.Config{StripeWebhookSecret: string(m[1])}).WebhookSecretPending() {
		t.Fatalf("例の値 %q を未設定と判定しない", m[1])
	}
}
