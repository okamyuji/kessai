package httpxproto_test

import (
	"net/http/httptest"
	"testing"

	"github.com/okamyuji/kessai/internal/httpx/httpxproto"
)

func TestClientIP(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, remote, xff, want string
	}{
		{"ポートを外す", "192.0.2.1:5678", "", "192.0.2.1"},
		{"ポートなし", "192.0.2.1", "", "192.0.2.1"},
		{"IPv6", "[2001:db8::1]:443", "", "2001:db8::1"},
		{"XFFは1件ならそれ", "10.0.0.5:80", "198.51.100.7", "198.51.100.7"},
		{"XFFはプロキシが足した末尾を使う", "10.0.0.5:80", "203.0.113.9, 198.51.100.7", "198.51.100.7"},
		{"末尾の空白を外す", "10.0.0.5:80", "203.0.113.9,  198.51.100.7 ", "198.51.100.7"},
		{"末尾が空ならRemoteAddr", "10.0.0.5:80", "203.0.113.9, ", "10.0.0.5"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = c.remote
			if c.xff != "" {
				r.Header.Set("X-Forwarded-For", c.xff)
			}
			if got := httpxproto.ClientIP(r, 1); got != c.want {
				t.Fatalf("ClientIP=%q want %q", got, c.want)
			}
		})
	}
}

// X-Forwarded-Forが複数行で届いても、最後の行の末尾（プロキシが足した値）を使う
func TestClientIP_MultipleXFFLines(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:80"
	r.Header.Add("X-Forwarded-For", "203.0.113.99")
	r.Header.Add("X-Forwarded-For", "198.51.100.7")
	if got := httpxproto.ClientIP(r, 1); got != "198.51.100.7" {
		t.Fatalf("ClientIP=%q want 198.51.100.7", got)
	}
}

// CloudFrontとALBの2段を通ると、利用者のIPは末尾から2番目にある（末尾はALBが足したCloudFrontのIP）
func TestClientIP_TrustedHops(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, xff, want string
		hops            int
	}{
		{"2段なら末尾から2番目", "203.0.113.99, 198.51.100.7, 130.176.0.1", "198.51.100.7", 2},
		{"偽の先頭は使わない", "1.1.1.1, 2.2.2.2, 198.51.100.7, 130.176.0.1", "198.51.100.7", 2},
		{"値が段数より少なければRemoteAddr", "130.176.0.1", "10.0.0.5", 2},
		{"段数ちょうどなら先頭", "198.51.100.7, 130.176.0.1", "198.51.100.7", 2},
		{"選んだ値が空ならRemoteAddr", " , 130.176.0.1", "10.0.0.5", 2},
		{"0段は中継なしとしてRemoteAddr", "198.51.100.7, 130.176.0.1", "10.0.0.5", 0},
		{"1段なら末尾", "198.51.100.7, 130.176.0.1", "130.176.0.1", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := httptest.NewRequest("GET", "/", nil)
			r.RemoteAddr = "10.0.0.5:80"
			r.Header.Set("X-Forwarded-For", c.xff)
			if got := httpxproto.ClientIP(r, c.hops); got != c.want {
				t.Fatalf("ClientIP=%q want %q", got, c.want)
			}
		})
	}
}
