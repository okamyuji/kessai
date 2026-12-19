package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/config"
	"github.com/okamyuji/kessai/internal/platform/money"
)

func TestNewStripeClientUsesConfiguredMockURL(t *testing.T) {
	requests := make(chan string, 1)
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"pi_mock","client_secret":"pi_mock_secret","status":"requires_payment_method","amount":1000}`))
	}))
	t.Cleanup(mock.Close)

	client := newStripeClient(config.Config{
		StripeSecretKey: "not-a-real-key",
		StripeMockURL:   mock.URL,
	}, breaker.New(breaker.DefaultConfig()))
	intent, err := client.CreatePaymentIntent(context.Background(), stripeclient.CreateIntentRequest{
		IdempotencyMaster: "master_mock_url_test",
		Amount:            money.MustNew(1000),
		CaptureMode:       "manual",
		Description:       "mock URL test",
	})
	if err != nil {
		t.Fatalf("CreatePaymentIntent: %v", err)
	}
	if request := <-requests; request != "POST /v1/payment_intents" {
		t.Fatalf("request = %q", request)
	}
	if intent.ID != "pi_mock" || intent.ClientSecret != "pi_mock_secret" {
		t.Fatalf("intent = %+v", intent)
	}
}

func TestNewAdminMuxRequiresLoginForProtectedRoutes(t *testing.T) {
	eventsCalled := false
	mux := newAdminMux(&admin.Deps{}, func(http.ResponseWriter, *http.Request) { eventsCalled = true })
	routes := []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/events"},
		{http.MethodGet, "/events/stream"},
		{http.MethodGet, "/payments/p1"},
		{http.MethodPost, "/payments/p1/refund"},
		{http.MethodPost, "/payments/p1/capture"},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(rt.method, rt.path, nil))
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/login" {
				t.Fatalf("未ログインはログイン画面へ送るべき: code=%d location=%q", rec.Code, rec.Header().Get("Location"))
			}
		})
	}
	if eventsCalled {
		t.Fatal("未ログインでイベント配信を始めてはいけない")
	}
}

type fixedSessions struct{}

func (fixedSessions) CreateSession(context.Context, string, time.Duration) (string, error) {
	return "sid", nil
}
func (fixedSessions) LookupSession(context.Context, string) (string, error) { return "admin-1", nil }
func (fixedSessions) DestroySession(context.Context, string) error          { return nil }

func TestNewAdminMuxRoutesEventsStreamToSSEHandler(t *testing.T) {
	eventsCalled := false
	mux := newAdminMux(&admin.Deps{Sessions: fixedSessions{}}, func(http.ResponseWriter, *http.Request) { eventsCalled = true })
	req := httptest.NewRequest(http.MethodGet, "/events/stream", nil)
	req.AddCookie(&http.Cookie{Name: admin.SessionCookieName, Value: "sid", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if !eventsCalled {
		t.Fatal("ログイン済みの GET /events/stream はSSEハンドラへ届くべき")
	}
}
