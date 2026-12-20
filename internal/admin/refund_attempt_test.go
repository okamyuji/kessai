package admin_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	stripe "github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/payment/statemachine"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/problem"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// errConnReset Stripeが処理したかどうか分からない通信の失敗
var errConnReset = errors.New("connection reset by peer")

// failLedgerWrites 台帳への書き込みを失敗させるトリガーを置き、外す関数を返す
func failLedgerWrites(t *testing.T, pool *pgxpool.Pool) func() {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CREATE OR REPLACE FUNCTION fail_ledger() RETURNS trigger AS $$
		BEGIN RAISE EXCEPTION 'ledger down'; END $$ LANGUAGE plpgsql`); err != nil {
		t.Fatalf("function: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TRIGGER fail_ledger BEFORE INSERT ON ledger_entries FOR EACH ROW EXECUTE FUNCTION fail_ledger()`); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	return func() {
		if _, err := pool.Exec(ctx, `DROP TRIGGER fail_ledger ON ledger_entries`); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}
	}
}

// ageAttempts 試行を待ち時間より前に作ったことにする
func ageAttempts(t *testing.T, pool *pgxpool.Pool, paymentID string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE refund_attempts SET created_at = now() - interval '11 minutes' WHERE payment_id = $1`, paymentID); err != nil {
		t.Fatalf("age: %v", err)
	}
}

// attemptStatuses 連番の順に試行の状態を返す
func attemptStatuses(t *testing.T, pool *pgxpool.Pool, paymentID string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT status::text FROM refund_attempts WHERE payment_id = $1 ORDER BY seq`, paymentID)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// refundBooked 返金累計と台帳の返金行（借方）の数を返す
func refundBooked(t *testing.T, pool *pgxpool.Pool, paymentID string) (refunded int64, ledgerRows int) {
	t.Helper()
	ctx := context.Background()
	pay, err := sqlc.New(pool).GetPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM ledger_entries WHERE payment_id = $1 AND account = 'refunds' AND side = 'debit'`,
		paymentID).Scan(&ledgerRows); err != nil {
		t.Fatalf("ledger: %v", err)
	}
	return pay.RefundedJpy, ledgerRows
}

func assertState(t *testing.T, pool *pgxpool.Pool, s *stubStripeRefund, paymentID string, wantSeqs []int, wantStatuses []string, wantRefunded int64, wantLedger int) {
	t.Helper()
	if got := s.sentSeqs(); !slices.Equal(got, wantSeqs) {
		t.Errorf("Stripeへ送った連番=%v want %v", got, wantSeqs)
	}
	if got := attemptStatuses(t, pool, paymentID); !slices.Equal(got, wantStatuses) {
		t.Errorf("試行の状態=%v want %v", got, wantStatuses)
	}
	refunded, rows := refundBooked(t, pool, paymentID)
	if refunded != wantRefunded || rows != wantLedger {
		t.Errorf("返金累計=%d 台帳の返金行=%d want %d %d", refunded, rows, wantRefunded, wantLedger)
	}
}

func TestRefund_records_refund_from_stripe_instead_of_refunding_again_after_lost_db_write(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	var restore func()
	s.afterSuccess = func() { restore = failLedgerWrites(t, pool) }
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1"); err == nil {
		t.Fatal("DBへの反映が失敗したのにエラーにならなかった")
	}
	restore()
	s.afterSuccess = nil
	ageAttempts(t, pool, paymentID)

	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2")

	if !errors.Is(err, admin.ErrRefundedChanged) {
		t.Fatalf("err=%v want ErrRefundedChanged", err)
	}
	assertState(t, pool, s, paymentID, []int{1}, []string{"succeeded"}, 300, 1)
	var actor string
	if err := pool.QueryRow(ctx, `SELECT actor FROM audit_logs WHERE subject_id = $1 AND action = 'refund'`, paymentID).Scan(&actor); err != nil || actor != "admin-1" {
		t.Fatalf("監査ログの操作者=%q err=%v want admin-1", actor, err)
	}
}

func TestRefund_refuses_while_previous_attempt_may_still_be_in_flight(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.errAfterCreate = errConnReset
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1"); !errors.Is(err, admin.ErrRefundOutcomeUnknown) {
		t.Fatalf("先行 err=%v want ErrRefundOutcomeUnknown", err)
	}
	s.errAfterCreate = nil

	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2")

	if !errors.Is(err, admin.ErrRefundInProgress) {
		t.Fatalf("err=%v want ErrRefundInProgress", err)
	}
	if s.listCalls != 0 {
		t.Fatalf("待ち時間の間にStripeの一覧を引いた: %d", s.listCalls)
	}
	assertState(t, pool, s, paymentID, []int{1}, []string{"reserved"}, 0, 0)
}

func TestRefund_books_unknown_outcome_found_at_stripe_and_stops_the_new_request(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.errAfterCreate = errConnReset
	_, _ = deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1")
	s.errAfterCreate = nil
	ageAttempts(t, pool, paymentID)

	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2")

	if !errors.Is(err, admin.ErrRefundedChanged) {
		t.Fatalf("err=%v want ErrRefundedChanged", err)
	}
	if s.listCalls != 1 {
		t.Fatalf("一覧の呼び出し=%d want 1", s.listCalls)
	}
	assertState(t, pool, s, paymentID, []int{1}, []string{"succeeded"}, 300, 1)
}

func TestRefund_marks_unknown_outcome_missing_at_stripe_failed_and_sends_new_refund(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.err = errConnReset
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1"); !errors.Is(err, admin.ErrRefundOutcomeUnknown) {
		t.Fatalf("先行 err=%v want ErrRefundOutcomeUnknown", err)
	}
	s.err = nil
	ageAttempts(t, pool, paymentID)

	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2")

	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if res.RefundedJPY != 300 {
		t.Fatalf("res=%+v", res)
	}
	assertState(t, pool, s, paymentID, []int{1, 2}, []string{"failed", "succeeded"}, 300, 1)
}

func TestRefund_marks_attempt_failed_at_once_when_stripe_rejects(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"カードの拒否", &stripe.Error{HTTPStatusCode: 402, Type: stripe.ErrorTypeCard}},
		{"ブレーカーが開いている", stripeclient.ErrPSPUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool := requirePG(t)
			ctx := context.Background()
			paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
			s.err = c.err
			if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1"); !errors.Is(err, c.err) {
				t.Fatalf("先行 err=%v want %v", err, c.err)
			}
			s.err = nil

			if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-1"); err != nil {
				t.Fatalf("err=%v", err)
			}

			if s.listCalls != 0 {
				t.Fatalf("断られた試行の照合で一覧を引いた: %d", s.listCalls)
			}
			assertState(t, pool, s, paymentID, []int{1, 2}, []string{"failed", "succeeded"}, 300, 1)
		})
	}
}

func TestRefund_does_not_book_refund_stripe_reports_failed_or_canceled(t *testing.T) {
	for _, status := range []string{"failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			pool := requirePG(t)
			ctx := context.Background()
			paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
			s.createStatus = status

			_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")

			if !errors.Is(err, admin.ErrRefundFailedAtStripe) {
				t.Fatalf("err=%v want ErrRefundFailedAtStripe", err)
			}
			assertState(t, pool, s, paymentID, []int{1}, []string{"failed"}, 0, 0)
		})
	}
}

func TestRefund_keeps_refund_stripe_reports_in_progress_unbooked_and_blocks_next_refund(t *testing.T) {
	for _, status := range []string{"pending", "requires_action"} {
		t.Run(status, func(t *testing.T) {
			pool := requirePG(t)
			ctx := context.Background()
			paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
			s.createStatus = status

			res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")

			if err != nil || !res.Processing || res.RefundedJPY != 0 {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			assertState(t, pool, s, paymentID, []int{1}, []string{"processing"}, 0, 0)
			if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(200), "次", "admin-2"); !errors.Is(err, admin.ErrRefundProcessing) {
				t.Fatalf("処理中の間の次の返金 err=%v want ErrRefundProcessing", err)
			}
			assertState(t, pool, s, paymentID, []int{1}, []string{"processing"}, 0, 0)
		})
	}
}

func TestRefund_books_processing_refund_stripe_now_reports_succeeded_and_stops_new_request(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.createStatus = "pending"
	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1")
	if err != nil {
		t.Fatal(err)
	}
	s.setStatus(res.StripeRef, "succeeded")

	_, err = deps.ExecuteRefund(ctx, paymentID, money.MustNew(200), "後続", "admin-2")

	if !errors.Is(err, admin.ErrRefundedChanged) {
		t.Fatalf("err=%v want ErrRefundedChanged", err)
	}
	assertState(t, pool, s, paymentID, []int{1}, []string{"succeeded"}, 300, 1)
}

func TestRefund_marks_processing_refund_stripe_now_reports_failed_and_sends_new_refund(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.createStatus = "pending"
	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1")
	if err != nil {
		t.Fatal(err)
	}
	s.setStatus(res.StripeRef, "failed")
	s.createStatus = ""

	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2"); err != nil {
		t.Fatalf("err=%v", err)
	}

	assertState(t, pool, s, paymentID, []int{1, 2}, []string{"failed", "succeeded"}, 300, 1)
}

func TestRefund_marks_attempt_failed_when_stripe_lists_it_failed_and_sends_new_refund(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.createStatus, s.errAfterCreate = "failed", errConnReset
	_, _ = deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1")
	s.createStatus, s.errAfterCreate = "", nil
	ageAttempts(t, pool, paymentID)

	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2"); err != nil {
		t.Fatalf("err=%v", err)
	}

	assertState(t, pool, s, paymentID, []int{1, 2}, []string{"failed", "succeeded"}, 300, 1)
}

func TestRefund_keeps_attempt_pending_when_stripe_list_fails(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.errAfterCreate = errConnReset
	_, _ = deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1")
	s.errAfterCreate = nil
	ageAttempts(t, pool, paymentID)
	s.listErr = errors.New("list down")

	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "後続", "admin-2")

	if !errors.Is(err, s.listErr) {
		t.Fatalf("err=%v want list down", err)
	}
	assertState(t, pool, s, paymentID, []int{1}, []string{"reserved"}, 0, 0)
}

func TestRefund_concurrent_submits_from_same_screen_send_one_refund(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s.during = func() {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
	}
	submit := func() int {
		r := newPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=300&refunded_jpy=0")
		r.SetPathValue("payment_id", paymentID)
		return recordAndCall(deps.Refund, r).Code
	}
	first := make(chan int)
	go func() { first <- submit() }()
	<-started

	second := submit()
	close(release)

	if second != http.StatusConflict {
		t.Fatalf("後続のstatus=%d want 409", second)
	}
	if code := <-first; code != http.StatusOK {
		t.Fatalf("先行のstatus=%d want 200", code)
	}
	assertState(t, pool, s, paymentID, []int{1}, []string{"succeeded"}, 300, 1)
}

func TestRefund_rejects_payment_whose_state_does_not_allow_refund_before_calling_stripe(t *testing.T) {
	for _, state := range []string{"authorized", "refunded"} {
		t.Run(state, func(t *testing.T) {
			pool := requirePG(t)
			ctx := context.Background()
			paymentID, deps, _, s := setupPaymentInState(t, ctx, pool, state)

			_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")

			if !errors.Is(err, statemachine.ErrInvalidTransition) {
				t.Fatalf("err=%v want ErrInvalidTransition", err)
			}
			assertState(t, pool, s, paymentID, nil, nil, 0, 0)
		})
	}
}

func TestRefundHandler_reports_unknown_outcome_then_in_progress(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	submit := func() (int, string) {
		r := newPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=300&refunded_jpy=0")
		r.SetPathValue("payment_id", paymentID)
		rr := recordAndCall(deps.Refund, r)
		return rr.Code, rr.Body.String()
	}
	s.errAfterCreate = errConnReset

	code, body := submit()

	if code != http.StatusInternalServerError || !strings.Contains(body, "10分ほど後に、もう一度返金を送るとStripeの結果と照合して確定します") {
		t.Fatalf("結果が分からないとき status=%d body=%s", code, body)
	}
	s.errAfterCreate = nil
	code, body = submit()
	if code != http.StatusConflict || !strings.Contains(body, string(problem.TypeIdempotencyInProgress)) {
		t.Fatalf("処理中のとき status=%d body=%s", code, body)
	}
}

func TestRefund_keeps_refund_with_id_but_empty_status_processing_and_blocks_next_refund(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.emptyStatus = true

	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")
	if err != nil || !res.Processing {
		t.Fatalf("res=%+v err=%v want 処理中", res, err)
	}
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1"); !errors.Is(err, admin.ErrRefundProcessing) {
		t.Fatalf("2回目 err=%v want ErrRefundProcessing", err)
	}
	assertState(t, pool, s, paymentID, []int{1}, []string{"processing"}, 0, 0)
}

func TestRefundHandler_reports_record_failure_after_stripe_success_and_keeps_attempt_open(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	// Stripeの成功の直後に状態を変え、記帳の状態遷移を失敗させる
	s.afterSuccess = func() {
		if _, err := pool.Exec(ctx, `UPDATE payments SET state = 'authorized' WHERE id = $1`, paymentID); err != nil {
			t.Errorf("state: %v", err)
		}
	}
	r := newPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=300&refunded_jpy=0")
	r.SetPathValue("payment_id", paymentID)

	rr := recordAndCall(deps.Refund, r)

	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "Stripeには返金がある可能性があります") {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	assertState(t, pool, s, paymentID, []int{1}, []string{"reserved"}, 0, 0)
}

func TestRefund_still_refuses_nine_minutes_after_unknown_outcome_without_asking_stripe(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.err = errConnReset
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1"); !errors.Is(err, admin.ErrRefundOutcomeUnknown) {
		t.Fatalf("1回目 err=%v", err)
	}
	s.err = nil
	if _, err := pool.Exec(ctx, `UPDATE refund_attempts SET created_at = now() - interval '9 minutes' WHERE payment_id = $1`, paymentID); err != nil {
		t.Fatal(err)
	}

	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")

	if !errors.Is(err, admin.ErrRefundInProgress) || s.listCalls != 0 {
		t.Fatalf("err=%v 一覧の呼び出し=%d want ErrRefundInProgress 0", err, s.listCalls)
	}
}

func TestRefund_saves_stripe_refund_id_on_attempt(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, _ := setupCapturedPayment(t, ctx, pool)

	res, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")

	if err != nil {
		t.Fatalf("ExecuteRefund: %v", err)
	}
	var saved *string
	if err := pool.QueryRow(ctx, `SELECT stripe_refund_id FROM refund_attempts WHERE payment_id = $1`, paymentID).Scan(&saved); err != nil {
		t.Fatal(err)
	}
	if saved == nil || *saved != res.StripeRef {
		t.Fatalf("保存した返金ID=%v want %s", saved, res.StripeRef)
	}
}

func TestRefund_does_not_take_other_attempts_refund_as_result_of_unknown_attempt(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "1件目", "admin-1"); err != nil {
		t.Fatalf("1件目: %v", err)
	}
	s.err = errConnReset
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(200), "2件目", "admin-1"); !errors.Is(err, admin.ErrRefundOutcomeUnknown) {
		t.Fatalf("2件目 err=%v", err)
	}
	s.err = nil
	ageAttempts(t, pool, paymentID)

	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(200), "3件目", "admin-1"); err != nil {
		t.Fatalf("3件目: %v", err)
	}

	assertState(t, pool, s, paymentID, []int{1, 2, 3}, []string{"succeeded", "failed", "succeeded"}, 500, 2)
}

func TestRefund_refuses_when_another_open_attempt_appears_while_settling_previous_one(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	paymentID, deps, _, s := setupCapturedPayment(t, ctx, pool)
	s.err = errConnReset
	if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1"); !errors.Is(err, admin.ErrRefundOutcomeUnknown) {
		t.Fatalf("1回目 err=%v", err)
	}
	s.err = nil
	ageAttempts(t, pool, paymentID)
	s.onList = func() {
		s.onList = nil
		if _, err := pool.Exec(ctx, `INSERT INTO refund_attempts (id, payment_id, seq, amount_jpy, reason, actor, created_at)
			VALUES ('01JZZZZZZZZZZZZZZZZZZZZZZZ', $1, 9, 100, '割り込み', 'admin-2', now() - interval '11 minutes')`, paymentID); err != nil {
			t.Errorf("insert: %v", err)
		}
	}

	_, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "理由", "admin-1")

	if !errors.Is(err, admin.ErrRefundInProgress) {
		t.Fatalf("err=%v want ErrRefundInProgress", err)
	}
	if got := s.sentSeqs(); !slices.Equal(got, []int{1}) {
		t.Fatalf("Stripeへ送った連番=%v want [1]", got)
	}
}

func TestRefundHandler_rejects_reason_with_nul_or_invalid_utf8_before_recording(t *testing.T) {
	for name, reason := range map[string]string{"NUL": "a%00b", "UTF-8として不正": "%ff%fe"} {
		t.Run(name, func(t *testing.T) {
			pool := requirePG(t)
			paymentID, deps, _, s := setupCapturedPayment(t, context.Background(), pool)
			r := newPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=300&refunded_jpy=0&reason="+reason)
			r.SetPathValue("payment_id", paymentID)

			rr := recordAndCall(deps.Refund, r)

			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			assertState(t, pool, s, paymentID, nil, nil, 0, 0)
		})
	}
}
