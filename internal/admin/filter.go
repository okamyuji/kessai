package admin

import (
	"errors"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// MaxPage 一覧のページ番号の上限。OFFSET（int32）があふれないようにする。
const MaxPage = 10000

// jst 管理画面の日付はJSTで入力・表示します。
var jst = time.FixedZone("JST", 9*60*60)

// PaymentFilter 決済一覧の絞り込み条件。不正な値の条件は無効（nil、Valid=false、空文字）にします。
type PaymentFilter struct {
	State *sqlc.PaymentState
	// From、To は [From, To) の半開区間。To は入力した日の翌日 00:00 JST。
	From, To pgtype.Timestamptz
	// FromDate、ToDate は画面のフォームへ戻す入力値（YYYY-MM-DD）。
	FromDate, ToDate string
	Page             int32
}

// ParsePaymentFilter クエリ文字列 state, from, to, page を解釈します。
func ParsePaymentFilter(q url.Values) PaymentFilter {
	f := PaymentFilter{Page: 1}
	if s := sqlc.PaymentState(q.Get("state")); s.Valid() {
		f.State = &s
	}
	if d, ok := parseJSTDate(q.Get("from")); ok {
		f.From = pgtype.Timestamptz{Time: d, Valid: true}
		f.FromDate = q.Get("from")
	}
	if d, ok := parseJSTDate(q.Get("to")); ok {
		f.To = pgtype.Timestamptz{Time: d.AddDate(0, 0, 1), Valid: true}
		f.ToDate = q.Get("to")
	}
	// 範囲外の数字は ParseInt が int32 の上限か下限とErrRangeを返すので、上限側は MaxPage に丸める
	if p, err := strconv.ParseInt(q.Get("page"), 10, 32); (err == nil || errors.Is(err, strconv.ErrRange)) && p > 0 {
		f.Page = int32(min(p, MaxPage))
	}
	return f
}

func parseJSTDate(v string) (time.Time, bool) {
	d, err := time.ParseInLocation(time.DateOnly, v, jst)
	return d, err == nil
}
