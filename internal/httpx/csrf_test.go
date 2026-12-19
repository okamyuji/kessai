package httpx_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/okamyuji/kessai/internal/httpx"
)

func TestCSRF_mismatch_tells_user_to_reopen_page(t *testing.T) {
	mw := httpx.NewCSRF([]byte(strings.Repeat("k", 32)), true, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("CSRFの無い要求が次のハンドラに届いた")
	}))
	r := httptest.NewRequest(http.MethodPost, "/admin/payments/p1/refund", nil)
	r.Header.Set("HX-Request", "true")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)
	// HX-Refreshで読み直すと成功と見分けが付かないので、失敗の理由と次の操作を画面に出す
	if rr.Code != http.StatusUnauthorized || rr.Header().Get("HX-Refresh") != "" || !strings.Contains(rr.Body.String(), "画面を開き直してから操作し直してください") {
		t.Errorf("code=%d HX-Refresh=%q body=%s", rr.Code, rr.Header().Get("HX-Refresh"), rr.Body.String())
	}
}
