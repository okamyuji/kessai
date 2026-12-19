package stripeclient_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	stripe "github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
)

func newRetrieveClient(t *testing.T, status int, br *breaker.Breaker) (stripeclient.Client, *atomic.Int32, *atomic.Value) {
	t.Helper()
	var calls atomic.Int32
	var path atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		path.Store(r.Method + " " + r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = w.Write([]byte(`{"error":{"type":"api_error","message":"boom"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"pi_x","object":"payment_intent","client_secret":"pi_x_secret_y","status":"requires_payment_method","amount":1000}`))
	}))
	t.Cleanup(srv.Close)
	backends := &stripe.Backends{
		API: stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(srv.URL), MaxNetworkRetries: stripe.Int64(0)}),
	}
	return stripeclient.NewWithBackend("not-a-real-key", backends, br), &calls, &path
}

func TestRetrievePaymentIntent_ReturnsClientSecretFromStripe(t *testing.T) {
	client, calls, path := newRetrieveClient(t, http.StatusOK, breaker.New(breaker.DefaultConfig()))
	intent, err := client.RetrievePaymentIntent(context.Background(), "pi_x")
	if err != nil {
		t.Fatalf("RetrievePaymentIntent: %v", err)
	}
	if intent.ClientSecret != "pi_x_secret_y" || calls.Load() != 1 || path.Load() != "GET /v1/payment_intents/pi_x" {
		t.Fatalf("intent=%+v calls=%d path=%v", intent, calls.Load(), path.Load())
	}
}

func TestRetrievePaymentIntent_FailureOpensBreakerThenSkipsStripe(t *testing.T) {
	br := breaker.New(breaker.Config{FailureWindow: 1, FailureThreshold: 1, OpenDuration: time.Hour, HalfOpenMaxProbes: 1})
	client, calls, _ := newRetrieveClient(t, http.StatusInternalServerError, br)

	if _, err := client.RetrievePaymentIntent(context.Background(), "pi_x"); err == nil || errors.Is(err, stripeclient.ErrPSPUnavailable) {
		t.Fatalf("1回目はStripeのエラーを返すはず: %v", err)
	}
	if br.State() != breaker.StateOpen {
		t.Fatalf("失敗をブレーカーに記録していない: %v", br.State())
	}
	if _, err := client.RetrievePaymentIntent(context.Background(), "pi_x"); !errors.Is(err, stripeclient.ErrPSPUnavailable) {
		t.Fatalf("Open中は ErrPSPUnavailable のはず: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Open中にStripeを呼んだ: calls=%d", calls.Load())
	}
}
