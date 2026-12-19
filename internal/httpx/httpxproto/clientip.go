package httpxproto

import (
	"net"
	"net/http"
	"strings"
)

// ClientIP レート制限の鍵にする送信元IPを返します。
// X-Forwarded-Forは利用者が先頭に任意の値を入れられるため、信頼する中継（hops段）が足した値だけを使います。
// 中継が1段（ALB）なら末尾、2段（CloudFrontとALB）なら末尾から2番目が利用者のIPです。
// 0以下は中継なしとして、X-Forwarded-Forを読まずに接続元を使います（直接公開したときに偽の値を信じない）。
// RemoteAddrは接続ごとにポートが変わるので、ポートを外します。
func ClientIP(r *http.Request, hops int) string {
	// 複数行で届いたときは1つの値としてつなぐ（RFC 9110 5.2）。Getは利用者が決める1行目を返してしまう
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	if i := len(parts) - hops; hops > 0 && i >= 0 {
		if ip := strings.TrimSpace(parts[i]); ip != "" {
			return ip
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
