package admin_test

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/okamyuji/kessai/internal/admin"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

func TestParsePaymentFilter_converts_jst_dates_to_half_open_range(t *testing.T) {
	f := admin.ParsePaymentFilter(url.Values{"from": {"2026-12-01"}, "to": {"2026-12-01"}})
	wantFrom := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	wantTo := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	if !f.From.Valid || !f.From.Time.Equal(wantFrom) {
		t.Fatalf("From=%v want %v", f.From, wantFrom)
	}
	if !f.To.Valid || !f.To.Time.Equal(wantTo) {
		t.Fatalf("To=%v want %v", f.To, wantTo)
	}
	if f.FromDate != "2026-12-01" || f.ToDate != "2026-12-01" {
		t.Fatalf("FromDate=%q ToDate=%q", f.FromDate, f.ToDate)
	}
}

func TestParsePaymentFilter_ignores_invalid_values(t *testing.T) {
	for _, q := range []url.Values{
		{"from": {"2026-13-01"}, "to": {"x"}, "state": {"bogus"}, "page": {"0"}},
		{"page": {"x"}},
		{"page": {"-3"}},
		{"page": {"-99999999999"}},
		{},
	} {
		f := admin.ParsePaymentFilter(q)
		if f.From.Valid || f.To.Valid || f.State != nil || f.Page != 1 {
			t.Fatalf("query=%v filter=%+v want all invalid and page 1", q, f)
		}
		if f.FromDate != "" || f.ToDate != "" {
			t.Fatalf("query=%v 不正な日付を画面に戻してはいけない: %+v", q, f)
		}
	}
}

func TestParsePaymentFilter_keeps_valid_page(t *testing.T) {
	if f := admin.ParsePaymentFilter(url.Values{"page": {"3"}}); f.Page != 3 {
		t.Fatalf("Page=%d want 3", f.Page)
	}
}

func TestParsePaymentFilter_caps_page(t *testing.T) {
	if f := admin.ParsePaymentFilter(url.Values{"page": {"99999999999"}}); f.Page != admin.MaxPage {
		t.Fatalf("Page=%d want %d", f.Page, admin.MaxPage)
	}
	if f := admin.ParsePaymentFilter(url.Values{"page": {"1000000"}}); f.Page != admin.MaxPage {
		t.Fatalf("Page=%d want %d", f.Page, admin.MaxPage)
	}
}

func TestParsePaymentFilter_accepts_each_payment_state(t *testing.T) {
	for _, s := range []sqlc.PaymentState{
		sqlc.PaymentStateCreated, sqlc.PaymentStateAuthorized, sqlc.PaymentStateCaptured, sqlc.PaymentStateCanceled,
		sqlc.PaymentStateExpired, sqlc.PaymentStateFailed, sqlc.PaymentStatePartiallyRefunded, sqlc.PaymentStateRefunded,
	} {
		f := admin.ParsePaymentFilter(url.Values{"state": {string(s)}})
		if f.State == nil || *f.State != s {
			t.Fatalf("state=%s filter=%v", s, f.State)
		}
	}
}

func TestListPaymentsFiltered_includes_2359_jst_and_excludes_next_midnight(t *testing.T) {
	pool := requirePG(t)
	ctx := context.Background()
	q := sqlc.New(pool)
	jst := time.FixedZone("JST", 9*60*60)
	ids := idgen.NewDefault()
	prodID := ids.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO products (id, name, price_jpy, tokusho_snapshot) VALUES ($1,'demo',1000,'{}'::jsonb)`, prodID); err != nil {
		t.Fatalf("seed product: %v", err)
	}
	insert := func(at time.Time) string {
		id := ids.New()
		if _, err := pool.Exec(ctx,
			`INSERT INTO payments (id, product_id, amount_jpy, created_at) VALUES ($1,$2,1000,$3)`, id, prodID, at); err != nil {
			t.Fatalf("seed payment: %v", err)
		}
		return id
	}
	before := insert(time.Date(2026, 11, 30, 23, 59, 59, 0, jst))
	first := insert(time.Date(2026, 12, 1, 0, 0, 0, 0, jst))
	last := insert(time.Date(2026, 12, 1, 23, 59, 59, 0, jst))
	after := insert(time.Date(2026, 12, 2, 0, 0, 0, 0, jst))

	f := admin.ParsePaymentFilter(url.Values{"from": {"2026-12-01"}, "to": {"2026-12-01"}})
	rows, err := q.ListPaymentsFiltered(ctx, sqlc.ListPaymentsFilteredParams{
		State: f.State, CreatedFrom: f.From, CreatedTo: f.To, Limit: 50, Offset: 0,
	})
	if err != nil {
		t.Fatalf("ListPaymentsFiltered: %v", err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r.ID] = true
	}
	if !got[first] || !got[last] || got[before] || got[after] || len(rows) != 2 {
		t.Fatalf("rows=%v want only %s and %s", got, first, last)
	}
}
