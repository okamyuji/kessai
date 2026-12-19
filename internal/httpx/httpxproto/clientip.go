package httpxproto

import (
	"net"
	"net/http"
	"strings"
)

// ClientIP レート制限の鍵にする送信元IPを返します。
// X-Forwarded-Forは利用者が先頭に任意の値を入れられるため、ALBが末尾に足した値だけを使います。
// RemoteAddrは接続ごとにポートが変わるので、ポートを外します。
func ClientIP(r *http.Request) string {
	// 複数行で届いたときは1つの値としてつなぐ（RFC 9110 5.2）。Getは利用者が決める1行目を返してしまう
	if fwd := strings.Join(r.Header.Values("X-Forwarded-For"), ","); fwd != "" {
		if last := strings.TrimSpace(fwd[strings.LastIndex(fwd, ",")+1:]); last != "" {
			return last
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
