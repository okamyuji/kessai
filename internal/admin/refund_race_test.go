package admin_test

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// beforeNthQuery n回目のクエリを送る直前にhookを1回だけ呼ぶ
type beforeNthQuery struct {
	sqlc.DBTX
	n     int
	calls int
	hook  func()
}

func (b *beforeNthQuery) tick() {
	b.calls++
	if b.calls == b.n {
		b.hook()
	}
}

func (b *beforeNthQuery) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	b.tick()
	return b.DBTX.Exec(ctx, sql, args...)
}

func (b *beforeNthQuery) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	b.tick()
	return b.DBTX.Query(ctx, sql, args...)
}

func (b *beforeNthQuery) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	b.tick()
	return b.DBTX.QueryRow(ctx, sql, args...)
}

// 同じ画面からの先行の返金が、後続の要求のどの読み取りの合間に確定しても、Stripeへ別の連番で送らないことを検証する
func TestRefund_does_not_refund_twice_when_earlier_submit_commits_between_reads(t *testing.T) {
	for n := 2; n <= 4; n++ {
		t.Run(strconv.Itoa(n)+"回目のクエリの前", func(t *testing.T) {
			assertNoDoubleRefund(t, requirePG(t), n)
		})
	}
}

func assertNoDoubleRefund(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	ctx := context.Background()
	paymentID, deps, _, stripe := setupCapturedPayment(t, ctx, pool)
	racing := *deps
	racing.Queries = sqlc.New(&beforeNthQuery{DBTX: pool, n: n, hook: func() {
		// 後続の要求がStripeへ送った後の割り込みは、先行ではなく正当な2回目の返金になる
		if len(stripe.seqs) > 0 {
			return
		}
		if _, err := deps.ExecuteRefund(ctx, paymentID, money.MustNew(300), "先行", "admin-1"); err != nil {
			t.Errorf("先行の返金: %v", err)
		}
	}})

	r := newPOST(t, "/admin/payments/"+paymentID+"/refund", "amount_jpy=300&refunded_jpy=0")
	r.SetPathValue("payment_id", paymentID)
	rr := recordAndCall(racing.Refund, r)

	if slices.Contains(stripe.seqs, 2) {
		t.Fatalf("後続の要求が別の連番でStripeへ送った: seqs=%v status=%d", stripe.seqs, rr.Code)
	}
	pay, err := sqlc.New(pool).GetPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("GetPayment: %v", err)
	}
	if pay.RefundedJpy != 300 {
		t.Fatalf("返金累計=%d want 300", pay.RefundedJpy)
	}
	if rr.Code != http.StatusOK && rr.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}
