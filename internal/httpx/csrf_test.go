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

func TestCSRF_mismatch_asks_htmx_to_reload_the_page(t *testing.T) {
	mw := httpx.NewCSRF([]byte(strings.Repeat("k", 32)), true, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("CSRFの無い要求が次のハンドラに届いた")
	}))
	for _, tc := range []struct {
		name        string
		htmx        bool
		wantRefresh string
	}{
		{name: "htmxの要求は再読み込みさせて新しいトークンを渡す", htmx: true, wantRefresh: "true"},
		{name: "通常の要求はそのまま401", wantRefresh: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/admin/payments/p1/refund", nil)
			if tc.htmx {
				r.Header.Set("HX-Request", "true")
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)
			if rr.Code != http.StatusUnauthorized || rr.Header().Get("HX-Refresh") != tc.wantRefresh {
				t.Errorf("code=%d HX-Refresh=%q", rr.Code, rr.Header().Get("HX-Refresh"))
			}
		})
	}
}
