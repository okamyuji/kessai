package stripeclient_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	stripe "github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/payment/idempotency"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/money"
)

// recorded Stripeへ送られた要求の記録
type recorded struct {
	method, path, idemKey string
	form                  url.Values
}

// newCallsClient パスごとに決めた応答を返す偽のStripeにつないだClientを作る。statusが200以外ならエラー応答を返す
func newCallsClient(t *testing.T, status int) (stripeclient.Client, *breaker.Breaker, *[]recorded) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		reqs = append(reqs, recorded{r.Method, r.URL.Path, r.Header.Get("Idempotency-Key"), r.PostForm})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = w.Write([]byte(`{"error":{"type":"api_error","message":"boom"}}`))
			return
		}
		if r.URL.Path == "/v1/refunds" {
			_, _ = w.Write([]byte(`{"id":"re_1","object":"refund","status":"succeeded","amount":300,"payment_intent":"pi_x"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"pi_x","object":"payment_intent","client_secret":"pi_x_secret_y","status":"succeeded","amount":1000}`))
	}))
	t.Cleanup(srv.Close)
	br := breaker.New(breaker.Config{FailureWindow: 1, FailureThreshold: 1, OpenDuration: time.Hour, HalfOpenMaxProbes: 1})
	backends := &stripe.Backends{
		API: stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(srv.URL), MaxNetworkRetries: stripe.Int64(0)}),
	}
	return stripeclient.NewWithBackend("not-a-real-key", backends, br), br, &reqs
}

func mustDerive(t *testing.T, master string, op idempotency.Operation, seq int) string {
	t.Helper()
	k, err := idempotency.Derive(master, op, seq)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestCreatePaymentIntent_SendsManualCaptureWithDerivedKey(t *testing.T) {
	client, br, reqs := newCallsClient(t, http.StatusOK)
	intent, err := client.CreatePaymentIntent(context.Background(), stripeclient.CreateIntentRequest{
		IdempotencyMaster: "m1", Amount: money.MustNew(1000), CaptureMode: "manual", Description: "デモ",
	})
	if err != nil || intent.ID != "pi_x" {
		t.Fatalf("intent=%+v err=%v", intent, err)
	}
	r := (*reqs)[0]
	if r.method != "POST" || r.path != "/v1/payment_intents" || r.idemKey != mustDerive(t, "m1", idempotency.OpCreate, 0) ||
		r.form.Get("amount") != "1000" || r.form.Get("currency") != "jpy" || r.form.Get("capture_method") != "manual" {
		t.Fatalf("req=%+v", r)
	}
	if br.State() != breaker.StateClosed {
		t.Fatalf("state=%s", br.State())
	}
}

func TestCreatePaymentIntent_AutoCaptureOmitsCaptureMethod(t *testing.T) {
	client, _, reqs := newCallsClient(t, http.StatusOK)
	if _, err := client.CreatePaymentIntent(context.Background(), stripeclient.CreateIntentRequest{
		IdempotencyMaster: "m1", Amount: money.MustNew(1000), CaptureMode: "auto",
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := (*reqs)[0].form["capture_method"]; ok {
		t.Fatalf("autoなのにcapture_methodを送った: %v", (*reqs)[0].form)
	}
}

func TestCapturePaymentIntent_SendsAmountWithDerivedKey(t *testing.T) {
	client, _, reqs := newCallsClient(t, http.StatusOK)
	if _, err := client.CapturePaymentIntent(context.Background(), stripeclient.CaptureRequest{
		IdempotencyMaster: "m1", PaymentIntentID: "pi_x", Amount: money.MustNew(1000),
	}); err != nil {
		t.Fatal(err)
	}
	r := (*reqs)[0]
	if r.path != "/v1/payment_intents/pi_x/capture" || r.idemKey != mustDerive(t, "m1", idempotency.OpCapture, 0) || r.form.Get("amount_to_capture") != "1000" {
		t.Fatalf("req=%+v", r)
	}
}

func TestRefund_SendsSeqKeyAndReturnsView(t *testing.T) {
	client, _, reqs := newCallsClient(t, http.StatusOK)
	rf, err := client.Refund(context.Background(), stripeclient.RefundRequest{
		IdempotencyMaster: "m1", PaymentIntentID: "pi_x", Amount: money.MustNew(300), RefundSeq: 2, Reason: "requested_by_customer",
	})
	if err != nil {
		t.Fatal(err)
	}
	if rf.ID != "re_1" || rf.Status != "succeeded" || rf.AmountJPY != 300 || rf.PaymentIntentID != "pi_x" {
		t.Fatalf("rf=%+v", rf)
	}
	r := (*reqs)[0]
	if r.path != "/v1/refunds" || r.idemKey != mustDerive(t, "m1", idempotency.OpRefund, 2) ||
		r.form.Get("payment_intent") != "pi_x" || r.form.Get("amount") != "300" || r.form.Get("reason") != "requested_by_customer" {
		t.Fatalf("req=%+v", r)
	}
}

func TestPSPCalls_ServerErrorOpensBreaker(t *testing.T) {
	calls := map[string]func(stripeclient.Client) error{
		"create": func(c stripeclient.Client) error {
			_, err := c.CreatePaymentIntent(context.Background(), stripeclient.CreateIntentRequest{IdempotencyMaster: "m1", Amount: money.MustNew(1000)})
			return err
		},
		"capture": func(c stripeclient.Client) error {
			_, err := c.CapturePaymentIntent(context.Background(), stripeclient.CaptureRequest{IdempotencyMaster: "m1", PaymentIntentID: "pi_x", Amount: money.MustNew(1000)})
			return err
		},
		"refund": func(c stripeclient.Client) error {
			_, err := c.Refund(context.Background(), stripeclient.RefundRequest{IdempotencyMaster: "m1", PaymentIntentID: "pi_x", Amount: money.MustNew(300), RefundSeq: 1})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			client, br, _ := newCallsClient(t, http.StatusInternalServerError)
			if err := call(client); err == nil || errors.Is(err, stripeclient.ErrPSPUnavailable) {
				t.Fatalf("Stripeのエラーを返すはず: %v", err)
			}
			if br.State() != breaker.StateOpen {
				t.Fatalf("state=%s want open", br.State())
			}
			if err := call(client); !errors.Is(err, stripeclient.ErrPSPUnavailable) {
				t.Fatalf("Open中はErrPSPUnavailableのはず: %v", err)
			}
		})
	}
}

// 冪等キーを作れないのは手元の誤りなので、Stripeを呼ばず、ブレーカーにも数えない
func TestPSPCalls_KeyDerivationFailureIsNotCounted(t *testing.T) {
	calls := map[string]func(stripeclient.Client) error{
		"create": func(c stripeclient.Client) error {
			_, err := c.CreatePaymentIntent(context.Background(), stripeclient.CreateIntentRequest{Amount: money.MustNew(1000)})
			return err
		},
		"capture": func(c stripeclient.Client) error {
			_, err := c.CapturePaymentIntent(context.Background(), stripeclient.CaptureRequest{PaymentIntentID: "pi_x", Amount: money.MustNew(1000)})
			return err
		},
		"refund": func(c stripeclient.Client) error {
			_, err := c.Refund(context.Background(), stripeclient.RefundRequest{IdempotencyMaster: "m1", PaymentIntentID: "pi_x", Amount: money.MustNew(300), RefundSeq: 0})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			client, br, reqs := newCallsClient(t, http.StatusOK)
			if err := call(client); err == nil {
				t.Fatalf("エラーを返すはず")
			}
			if len(*reqs) != 0 || br.State() != breaker.StateClosed {
				t.Fatalf("reqs=%d state=%s", len(*reqs), br.State())
			}
		})
	}
}
