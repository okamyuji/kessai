package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/payment/statemachine"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
)

// 返金とキャプチャのエラーを、管理画面が表示する状態コードと問題の種別へ1対1で変換する
func TestTranslateRefundError_maps_each_error_to_status_and_type(t *testing.T) {
	d := &Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cases := []struct {
		err    error
		status int
		typ    string
	}{
		{ErrPaymentNotFound, http.StatusBadRequest, "/problems/validation"},
		{ErrExceedsAmount, http.StatusUnprocessableEntity, "/problems/refund-exceeds-amount"},
		{ErrRefundedChanged, http.StatusConflict, "/problems/invalid-transition"},
		{ErrRefundInProgress, http.StatusConflict, "/problems/idempotency-in-progress"},
		{ErrRefundProcessing, http.StatusConflict, "/problems/idempotency-in-progress"},
		{ErrRefundOutcomeUnknown, http.StatusInternalServerError, "/problems/internal"},
		{ErrRefundFailedAtStripe, http.StatusUnprocessableEntity, "/problems/psp-rejected"},
		{ErrRefundNotRecorded, http.StatusInternalServerError, "/problems/internal"},
		{&stripe.Error{HTTPStatusCode: http.StatusBadRequest, Code: "charge_already_refunded"}, http.StatusUnprocessableEntity, "/problems/psp-rejected"},
		{ErrNotCapturable, http.StatusConflict, "/problems/invalid-transition"},
		{statemachine.ErrInvalidTransition, http.StatusConflict, "/problems/invalid-transition"},
		{stripeclient.ErrPSPUnavailable, http.StatusServiceUnavailable, "/problems/psp-unavailable"},
		{errors.New("unexpected"), http.StatusInternalServerError, "/problems/internal"},
	}
	for _, c := range cases {
		t.Run(c.err.Error(), func(t *testing.T) {
			w := httptest.NewRecorder()
			// 包んだエラーでも同じ変換になることも確かめる
			d.translateRefundError(w, fmt.Errorf("wrapped: %w", c.err))
			var body struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("body: %v", err)
			}
			if w.Code != c.status || body.Type != c.typ {
				t.Fatalf("status=%d type=%q want %d %q", w.Code, body.Type, c.status, c.typ)
			}
		})
	}
}

// 結果を確定させるのは次の返金の送信なので、案内は画面を開き直すことでなく、もう一度送ることを求める
func TestTranslateRefundError_asks_to_send_refund_again_to_settle_outcome(t *testing.T) {
	d := &Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, err := range []error{ErrRefundInProgress, ErrRefundOutcomeUnknown, ErrRefundNotRecorded} {
		w := httptest.NewRecorder()
		d.translateRefundError(w, err)
		var body struct {
			Detail string `json:"detail"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
			t.Fatalf("body: %v", e)
		}
		if !strings.Contains(body.Detail, "もう一度返金を送") || strings.Contains(body.Detail, "開き直") {
			t.Errorf("%v: detail=%q", err, body.Detail)
		}
	}
}

// Stripeの拒否は理由を画面に出さず、再試行しても変わらないことを伝える
func TestTranslateRefundError_does_not_show_stripe_message_for_rejection(t *testing.T) {
	d := &Deps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w := httptest.NewRecorder()
	d.translateRefundError(w, &stripe.Error{HTTPStatusCode: http.StatusBadRequest, Msg: "secret-detail-from-stripe"})
	if strings.Contains(w.Body.String(), "secret-detail-from-stripe") || !strings.Contains(w.Body.String(), `"retryable":false`) {
		t.Fatalf("body=%s", w.Body.String())
	}
}
