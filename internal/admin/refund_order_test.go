package admin_test

import (
	"context"
	"testing"
	"time"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/money"
)

func TestRefund_stale_create_response_does_not_undo_booking_from_newer_webhook(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.createStatus = "pending"
	s.afterSuccess = func() {
		id := s.created[len(s.created)-1].ID
		s.setStatus(id, "succeeded")
		if err := deps.SyncRefund(ctx, id); err != nil {
			t.Fatalf("SyncRefund: %v", err)
		}
	}

	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")

	if err != nil {
		t.Fatalf("ExecuteRefund: %v", err)
	}
	assertRefundLedger(t, pool, paymentID, 1, 0, "partially_refunded", 300)
	if got := attemptStatuses(t, pool, paymentID); len(got) != 1 || got[0] != "succeeded" {
		t.Fatalf("試行=%v want [succeeded]", got)
	}
}

func TestApplyRefund_skips_status_read_before_the_one_already_applied(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	ref := refundThen(t, deps, s, paymentID, 300, "pending", "pending")
	stale, err := deps.ObserveRefund(ctx, ref)
	if err != nil {
		t.Fatalf("ObserveRefund: %v", err)
	}
	s.setStatus(ref, "succeeded")
	if err := deps.SyncRefund(ctx, ref); err != nil {
		t.Fatalf("SyncRefund: %v", err)
	}

	err = deps.ApplyObserved(ctx, stale)

	if err != nil {
		t.Fatalf("ApplyObserved: %v", err)
	}
	assertRefundLedger(t, pool, paymentID, 1, 0, "partially_refunded", 300)
}

func TestApplyRefund_rejects_refund_whose_payment_intent_or_amount_differs_from_attempt(t *testing.T) {
	for name, mutate := range map[string]func(*stripeclient.Refund){
		"PaymentIntent": func(rf *stripeclient.Refund) { rf.PaymentIntentID = "pi_other" },
		"金額":            func(rf *stripeclient.Refund) { rf.AmountJPY = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			pool := requirePG(t)
			ctx := context.Background()
			paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
			ref := refundThen(t, deps, s, paymentID, 300, "pending", "pending")
			obs, err := deps.ObserveRefund(ctx, ref)
			if err != nil {
				t.Fatalf("ObserveRefund: %v", err)
			}
			obs.Refund.Status = "succeeded"
			mutate(obs.Refund)

			err = deps.ApplyObserved(ctx, obs)

			if err == nil {
				t.Fatal("試行と合わない返金を反映した")
			}
			assertRefundLedger(t, pool, paymentID, 0, 0, "captured", 0)
		})
	}
}

func TestRefund_does_not_take_listed_refund_with_other_amount_as_result_of_unknown_attempt(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.errAfterCreate = errConnReset
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1"); err == nil {
		t.Fatal("結果不明なのにエラーにならなかった")
	}
	s.errAfterCreate = nil
	s.created[0].AmountJPY = 1
	ageAttempts(t, pool, paymentID)

	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2")

	if err == nil {
		t.Fatal("金額の合わない返金を試行の結果として扱った")
	}
	assertRefundLedger(t, pool, paymentID, 0, 0, "captured", 0)
	if got := attemptStatuses(t, pool, paymentID); len(got) != 1 || got[0] != "reserved" {
		t.Fatalf("試行=%v want [reserved]", got)
	}
}

var _ = admin.ErrRefundedChanged

func TestApplyPrepared_rejects_value_that_is_not_a_refund_read_from_stripe(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	_, deps, _, _ := setupCapturedPayment(t, ctx, pool)
	for name, v := range map[string]any{
		"別の型":  "re_x",
		"nil":  (*admin.ObservedRefund)(nil),
		"返金なし": &admin.ObservedRefund{},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := deps.Store.StartTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()

			err = deps.ApplyPrepared(ctx, tx, v)

			if err == nil {
				t.Fatal("読んでいない返金を受け付けた")
			}
		})
	}
}

func TestObserveRefund_records_db_time_from_before_reading_stripe(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	ref := refundThen(t, deps, s, paymentID, 300, "pending", "pending")
	var duringRead time.Time
	s.onGet = func() {
		if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&duringRead); err != nil {
			t.Fatal(err)
		}
	}

	obs, err := deps.ObserveRefund(ctx, ref)

	if err != nil {
		t.Fatalf("ObserveRefund: %v", err)
	}
	if !obs.ObservedAt.Before(duringRead) {
		t.Fatalf("記録した時刻=%v が読み取り中の時刻=%v より前でない", obs.ObservedAt, duringRead)
	}
}

func TestSyncRefund_books_refund_whose_send_was_delayed_after_attempt_was_marked_failed(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.err = errConnReset
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1"); err == nil {
		t.Fatal("結果不明なのにエラーにならなかった")
	}
	s.err = nil
	ageAttempts(t, pool, paymentID)
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2"); err != nil {
		t.Fatalf("後続の返金: %v", err)
	}
	var firstID string
	if err := pool.QueryRow(ctx, `SELECT id FROM refund_attempts WHERE payment_id = $1 AND seq = 1`, paymentID).Scan(&firstID); err != nil {
		t.Fatal(err)
	}
	delayed := stripeclient.Refund{ID: "re_delayed", Status: "succeeded", AmountJPY: 300, PaymentIntentID: "pi_test", AttemptID: firstID}
	s.created = append(s.created, delayed)

	err := deps.SyncRefund(ctx, delayed.ID)

	if err != nil {
		t.Fatalf("SyncRefund: %v", err)
	}
	assertRefundLedger(t, pool, paymentID, 2, 0, "partially_refunded", 600)
}
