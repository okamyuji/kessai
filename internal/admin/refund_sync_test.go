package admin_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// refundLedger 返金勘定の借方（記帳）と貸方（取り消し）の行数、決済の状態と返金累計を返す
func refundLedger(t *testing.T, pool *pgxpool.Pool, paymentID string) (booked, reversed int, state string, refunded int64) {
	t.Helper()
	ctx := context.Background()
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE side = 'debit'), count(*) FILTER (WHERE side = 'credit')
		FROM ledger_entries WHERE payment_id = $1 AND account = 'refunds'`, paymentID).Scan(&booked, &reversed); err != nil {
		t.Fatalf("ledger: %v", err)
	}
	pay, err := sqlc.New(pool).GetPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	return booked, reversed, string(pay.State), pay.RefundedJpy
}

func assertRefundLedger(t *testing.T, pool *pgxpool.Pool, paymentID string, wantBooked, wantReversed int, wantState string, wantRefunded int64) {
	t.Helper()
	booked, reversed, state, refunded := refundLedger(t, pool, paymentID)
	if booked != wantBooked || reversed != wantReversed || state != wantState || refunded != wantRefunded {
		t.Errorf("記帳=%d 取り消し=%d 状態=%s 返金累計=%d want %d %d %s %d",
			booked, reversed, state, refunded, wantBooked, wantReversed, wantState, wantRefunded)
	}
}

// refundThen 返金を送り、Stripe側のstatusを変えてからSyncRefundを呼ぶ
func refundThen(t *testing.T, deps *admin.Deps, s *stubStripeRefund, paymentID string, amount int64, createStatus, laterStatus string) string {
	t.Helper()
	ctx := context.Background()
	s.createStatus = createStatus
	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(amount), "理由", "admin-1")
	if err != nil {
		t.Fatalf("ExecuteRefund: %v", err)
	}
	s.createStatus = ""
	s.setStatus(res.StripeRef, laterStatus)
	if err := deps.SyncRefund(ctx, res.StripeRef); err != nil {
		t.Fatalf("SyncRefund: %v", err)
	}
	return res.StripeRef
}

func TestSyncRefund_reverses_booked_full_refund_stripe_later_fails(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, s := setupCapturedPayment(t, context.Background(), pool)

	refundThen(t, deps, s, paymentID, 1000, "succeeded", "failed")

	assertRefundLedger(t, pool, paymentID, 1, 1, "captured", 0)
	if got := attemptStatuses(t, pool, paymentID); len(got) != 1 || got[0] != "failed" {
		t.Fatalf("試行=%v want [failed]", got)
	}
	var actor string
	if err := pool.QueryRow(context.Background(),
		`SELECT actor FROM audit_logs WHERE subject_id = $1 AND action = 'refund_reversal'`, paymentID).Scan(&actor); err != nil || actor != "stripe" {
		t.Fatalf("取り消しの監査ログ actor=%q err=%v", actor, err)
	}
}

func TestSyncRefund_reverses_only_the_failed_one_of_two_refunds(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, s := setupCapturedPayment(t, context.Background(), pool)
	refundThen(t, deps, s, paymentID, 300, "succeeded", "succeeded")

	refundThen(t, deps, s, paymentID, 200, "succeeded", "canceled")

	assertRefundLedger(t, pool, paymentID, 2, 1, "partially_refunded", 300)
}

func TestSyncRefund_books_processing_refund_stripe_reports_succeeded(t *testing.T) {
	pool := requirePG(t)
	paymentID, deps, _, s := setupCapturedPayment(t, context.Background(), pool)

	refundThen(t, deps, s, paymentID, 300, "pending", "succeeded")

	assertRefundLedger(t, pool, paymentID, 1, 0, "partially_refunded", 300)
}

func TestSyncRefund_unbooks_refund_returned_to_requires_action_and_books_again_on_success(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	ref := refundThen(t, deps, s, paymentID, 300, "succeeded", "requires_action")
	assertRefundLedger(t, pool, paymentID, 1, 1, "captured", 0)

	s.setStatus(ref, "succeeded")
	if err := deps.SyncRefund(ctx, ref); err != nil {
		t.Fatal(err)
	}

	assertRefundLedger(t, pool, paymentID, 2, 1, "partially_refunded", 300)
	if got := attemptStatuses(t, pool, paymentID); len(got) != 1 || got[0] != "succeeded" {
		t.Fatalf("試行=%v want [succeeded]", got)
	}
}

func TestSyncRefund_keeps_failed_attempt_failed_when_older_event_arrives_late(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	ref := refundThen(t, deps, s, paymentID, 300, "succeeded", "failed")

	s.setStatus(ref, "succeeded")
	if err := deps.SyncRefund(ctx, ref); err != nil {
		t.Fatal(err)
	}

	assertRefundLedger(t, pool, paymentID, 1, 1, "captured", 0)
}

func TestSyncRefund_is_a_no_op_when_status_has_not_changed(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	ref := refundThen(t, deps, s, paymentID, 300, "succeeded", "succeeded")

	if err := deps.SyncRefund(ctx, ref); err != nil {
		t.Fatal(err)
	}

	assertRefundLedger(t, pool, paymentID, 1, 0, "partially_refunded", 300)
}

func TestSyncRefund_ignores_refund_not_made_from_admin_console(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.created = append(s.created, stripeclient.Refund{ID: "re_dashboard", Status: "failed", AmountJPY: 300, PaymentIntentID: "pi_x"})

	if err := deps.SyncRefund(ctx, "re_dashboard"); err != nil {
		t.Fatalf("err=%v", err)
	}

	assertRefundLedger(t, pool, paymentID, 0, 0, "captured", 0)
}

func TestSyncRefund_rejects_refund_whose_id_differs_from_the_one_recorded_for_the_attempt(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")
	if err != nil {
		t.Fatalf("ExecuteRefund: %v", err)
	}
	s.mu.Lock()
	other := s.created[0]
	other.ID, other.Status = "re_other", "failed"
	s.created = append(s.created, other)
	s.mu.Unlock()

	if err := deps.SyncRefund(ctx, other.ID); err == nil {
		t.Fatalf("別の返金IDで同じ試行を書き換えた: StripeRef=%s", res.StripeRef)
	}
	assertRefundLedger(t, pool, paymentID, 1, 0, "partially_refunded", 300)
}

func TestSyncRefund_unbooks_refund_returned_to_requires_action_while_another_refund_is_open(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	first, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")
	if err != nil {
		t.Fatalf("1件目: %v", err)
	}
	s.createStatus = "pending"
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(200), "理由", "admin-1"); err != nil {
		t.Fatalf("2件目: %v", err)
	}
	s.createStatus = ""

	s.setStatus(first.StripeRef, "requires_action")
	if err := deps.SyncRefund(ctx, first.StripeRef); err != nil {
		t.Fatalf("1件目が処理中に戻った: %v", err)
	}
	assertRefundLedger(t, pool, paymentID, 1, 1, "captured", 0)

	s.setStatus(first.StripeRef, "succeeded")
	if err := deps.SyncRefund(ctx, first.StripeRef); err != nil {
		t.Fatalf("1件目が成功に戻った: %v", err)
	}
	assertRefundLedger(t, pool, paymentID, 2, 1, "partially_refunded", 300)
}
