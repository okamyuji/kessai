package stripeclient_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	stripe "github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/money"
)

// stripe-goの既定ロガーは402以外のエラー応答をstderrに書き、client_secret以外は伏せない
func TestPSPErrors_are_not_logged_by_the_sdk(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"bad",` +
			`"payment_method":{"id":"pm_1","billing_details":{"email":"buyer@example.com"}}}}`))
	}))
	t.Cleanup(srv.Close)
	backends := &stripe.Backends{
		API: stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(srv.URL), MaxNetworkRetries: stripe.Int64(0)}),
	}
	br := breaker.New(breaker.Config{FailureWindow: 10, FailureThreshold: 10, OpenDuration: time.Hour, HalfOpenMaxProbes: 1})
	c := stripeclient.NewWithBackend("not-a-real-key", backends, br)

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	_, callErr := c.RetrievePaymentIntent(context.Background(), "pi_1")
	os.Stderr = orig
	_ = w.Close()
	logged, _ := io.ReadAll(r)
	if callErr == nil || strings.Contains(string(logged), "buyer@example.com") {
		t.Fatalf("err=%v stderr=%s", callErr, logged)
	}
}

// Stripeのエラー応答はPaymentIntentやPaymentMethodを丸ごと含むことがあり、stripe.ErrorのError()はそれをJSONで書き出す
func TestPSPErrors_do_not_carry_client_secrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"bad",` +
			`"payment_intent":{"id":"pi_1","client_secret":"not-a-real-secret"},` +
			`"setup_intent":{"id":"seti_1","client_secret":"not-a-real-secret"},` +
			`"payment_method":{"id":"pm_1","billing_details":{"email":"buyer@example.com"}},` +
			`"source":{"id":"card_1","object":"card","name":"buyer@example.com"}}}`))
	}))
	t.Cleanup(srv.Close)
	backends := &stripe.Backends{
		API: stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(srv.URL), MaxNetworkRetries: stripe.Int64(0)}),
	}
	br := breaker.New(breaker.Config{FailureWindow: 10, FailureThreshold: 10, OpenDuration: time.Hour, HalfOpenMaxProbes: 1})
	c := stripeclient.NewWithBackend("not-a-real-key", backends, br)
	ctx := context.Background()
	amount := money.MustNew(1000)
	master := "m1"

	calls := map[string]func() error{
		"Create": func() error {
			_, err := c.CreatePaymentIntent(ctx, stripeclient.CreateIntentRequest{Amount: amount, IdempotencyMaster: master})
			return err
		},
		"Capture": func() error {
			_, err := c.CapturePaymentIntent(ctx, stripeclient.CaptureRequest{PaymentIntentID: "pi_1", Amount: amount, IdempotencyMaster: master})
			return err
		},
		"Retrieve": func() error {
			_, err := c.RetrievePaymentIntent(ctx, "pi_1")
			return err
		},
		"Refund": func() error {
			_, err := c.Refund(ctx, stripeclient.RefundRequest{PaymentIntentID: "pi_1", Amount: amount, RefundSeq: 1, IdempotencyMaster: master})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			var se *stripe.Error
			if err == nil || strings.Contains(err.Error(), "not-a-real-secret") || strings.Contains(err.Error(), "buyer@example.com") || !errors.As(err, &se) || se.HTTPStatusCode != http.StatusBadRequest {
				t.Errorf("err=%v", err)
			}
		})
	}
}
