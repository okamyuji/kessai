package admin_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/okamyuji/kessai/internal/admin"
)

type expiredSessions struct{}

func (expiredSessions) CreateSession(context.Context, string, time.Duration) (string, error) {
	return "", errors.New("unused")
}
func (expiredSessions) LookupSession(context.Context, string) (string, error) {
	return "", errors.New("expired")
}
func (expiredSessions) DestroySession(context.Context, string) error { return nil }

func TestRequireAuth_RedirectsToLogin(t *testing.T) {
	deps := &admin.Deps{Sessions: expiredSessions{}}
	reached := false
	h := deps.RequireAuth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	for _, tc := range []struct {
		name      string
		cookie    bool
		htmx      bool
		restore   bool
		wantCode  int
		wantLoc   string
		wantHXRed string
	}{
		{name: "Cookieなしの通常の要求は303", wantCode: http.StatusSeeOther, wantLoc: "/admin/login"},
		{name: "セッション切れの通常の要求は303", cookie: true, wantCode: http.StatusSeeOther, wantLoc: "/admin/login"},
		{name: "Cookieなしのhtmx要求はHX-Redirect", htmx: true, wantCode: http.StatusUnauthorized, wantHXRed: "/admin/login"},
		{name: "セッション切れのhtmx要求はHX-Redirect", cookie: true, htmx: true, wantCode: http.StatusUnauthorized, wantHXRed: "/admin/login"},
		// htmxの履歴の復元はHX-Redirectを読まず、2xxと3xxの応答だけを本体に差し替える
		{name: "htmxの履歴の復元は303", cookie: true, htmx: true, restore: true, wantCode: http.StatusSeeOther, wantLoc: "/admin/login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/admin/payments/p1/refund", nil)
			if tc.cookie {
				r.Header.Set("Cookie", admin.SessionCookieName+"=old")
			}
			if tc.htmx {
				r.Header.Set("HX-Request", "true")
			}
			if tc.restore {
				r.Header.Set("HX-History-Restore-Request", "true")
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)
			if reached {
				t.Fatal("認証の無い要求が次のハンドラに届いた")
			}
			if rr.Code != tc.wantCode || rr.Header().Get("Location") != tc.wantLoc || rr.Header().Get("HX-Redirect") != tc.wantHXRed {
				t.Errorf("code=%d Location=%q HX-Redirect=%q", rr.Code, rr.Header().Get("Location"), rr.Header().Get("HX-Redirect"))
			}
		})
	}
}

type liveSessions struct{ expiredSessions }

func (liveSessions) LookupSession(context.Context, string) (string, error) { return "u1", nil }

func TestRequireAuth_forbids_caching_admin_pages(t *testing.T) {
	deps := &admin.Deps{Sessions: liveSessions{}}
	h := deps.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	r := httptest.NewRequest(http.MethodGet, "/admin/payments/p1", nil)
	r.Header.Set("Cookie", admin.SessionCookieName+"=live")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)
	// ログアウト後の「戻る」でブラウザのキャッシュから決済の画面を出さない
	if rr.Body.String() != "ok" || rr.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("body=%q Cache-Control=%q", rr.Body.String(), rr.Header().Get("Cache-Control"))
	}
}
