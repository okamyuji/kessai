package stripeclient_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	stripe "github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/money"
)

func TestRefund_SendsAttemptIDAsMetadata(t *testing.T) {
	client, _, reqs := newCallsClient(t, http.StatusOK)
	if _, err := client.Refund(context.Background(), stripeclient.RefundRequest{
		IdempotencyMaster: "m1", PaymentIntentID: "pi_x", Amount: money.MustNew(300), RefundSeq: 1, AttemptID: "att_1",
	}); err != nil {
		t.Fatal(err)
	}
	if got := (*reqs)[0].form.Get("metadata[kessai_refund_attempt_id]"); got != "att_1" {
		t.Fatalf("metadata=%q", got)
	}
}

// newListClient 返金一覧を2ページに分けて返す偽のStripeにつないだClientを作る
func newListClient(t *testing.T) (stripeclient.Client, *[]url.Values) {
	t.Helper()
	var mu sync.Mutex
	var queries []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet || r.URL.Path != "/v1/refunds" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("starting_after") == "" {
			_, _ = w.Write([]byte(`{"object":"list","url":"/v1/refunds","has_more":true,"data":[` +
				`{"id":"re_1","object":"refund","status":"succeeded","amount":300,"payment_intent":"pi_x","metadata":{"kessai_refund_attempt_id":"a1"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","url":"/v1/refunds","has_more":false,"data":[` +
			`{"id":"re_2","object":"refund","status":"failed","amount":200,"payment_intent":"pi_x","metadata":{}}]}`))
	}))
	t.Cleanup(srv.Close)
	br := breaker.New(breaker.Config{FailureWindow: 1, FailureThreshold: 1, OpenDuration: time.Hour, HalfOpenMaxProbes: 1})
	backends := &stripe.Backends{
		API: stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(srv.URL), MaxNetworkRetries: stripe.Int64(0)}),
	}
	return stripeclient.NewWithBackend("not-a-real-key", backends, br), &queries
}

func TestListRefunds_ReadsEveryPageForThePaymentIntent(t *testing.T) {
	client, queries := newListClient(t)

	got, err := client.ListRefunds(context.Background(), "pi_x")

	if err != nil {
		t.Fatal(err)
	}
	want := []stripeclient.Refund{
		{ID: "re_1", Status: "succeeded", AmountJPY: 300, PaymentIntentID: "pi_x", AttemptID: "a1"},
		{ID: "re_2", Status: "failed", AmountJPY: 200, PaymentIntentID: "pi_x"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got=%+v want=%+v", got, want)
	}
	if len(*queries) != 2 || (*queries)[0].Get("payment_intent") != "pi_x" || (*queries)[1].Get("starting_after") != "re_1" {
		t.Fatalf("queries=%v", *queries)
	}
}

func TestListRefunds_ServerErrorIsReturnedAndOpensBreaker(t *testing.T) {
	client, br, _ := newCallsClient(t, http.StatusInternalServerError)

	if _, err := client.ListRefunds(context.Background(), "pi_x"); err == nil {
		t.Fatal("エラーにならなかった")
	}
	if br.State() != breaker.StateOpen {
		t.Fatalf("breaker=%v", br.State())
	}
	if _, err := client.ListRefunds(context.Background(), "pi_x"); !errors.Is(err, stripeclient.ErrPSPUnavailable) {
		t.Fatalf("open時=%v", err)
	}
}

func TestRejected_IsTrueOnlyWhenStripeCreatedNothing(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"ブレーカーが開いていて送っていない", stripeclient.ErrPSPUnavailable, true},
		{"要求の誤り", fmt.Errorf("w: %w", &stripe.Error{HTTPStatusCode: 400, Type: stripe.ErrorTypeInvalidRequest}), true},
		{"カードの拒否", &stripe.Error{HTTPStatusCode: 402, Type: stripe.ErrorTypeCard}, true},
		{"回数制限（再試行の前の送信が処理済みのことがある）", &stripe.Error{HTTPStatusCode: 429}, false},
		{"同じキーの要求が処理中", &stripe.Error{HTTPStatusCode: 409}, false},
		{"冪等キーの不一致", &stripe.Error{HTTPStatusCode: 400, Type: stripe.ErrorTypeIdempotency}, false},
		{"Stripeの障害", &stripe.Error{HTTPStatusCode: 500}, false},
		{"通信の失敗", errors.New("connection reset"), false},
		{"取り消し", context.Canceled, false},
		{"エラーなし", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stripeclient.Rejected(c.err); got != c.want {
				t.Fatalf("Rejected=%v want %v", got, c.want)
			}
		})
	}
}

func TestGetRefund_ReadsCurrentStatusAndAttemptID(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"re_9","object":"refund","status":"failed","amount":400,"payment_intent":"pi_y","metadata":{"kessai_refund_attempt_id":"a9"}}`))
	}))
	t.Cleanup(srv.Close)
	br := breaker.New(breaker.Config{FailureWindow: 1, FailureThreshold: 1, OpenDuration: time.Hour, HalfOpenMaxProbes: 1})
	backends := &stripe.Backends{
		API: stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(srv.URL), MaxNetworkRetries: stripe.Int64(0)}),
	}
	client := stripeclient.NewWithBackend("not-a-real-key", backends, br)

	got, err := client.GetRefund(context.Background(), "re_9")

	if err != nil {
		t.Fatal(err)
	}
	want := stripeclient.Refund{ID: "re_9", Status: "failed", AmountJPY: 400, PaymentIntentID: "pi_y", AttemptID: "a9"}
	if *got != want || path != "GET /v1/refunds/re_9" {
		t.Fatalf("got=%+v path=%s", *got, path)
	}
}
