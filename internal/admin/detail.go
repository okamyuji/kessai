package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/okamyuji/kessai/internal/platform/problem"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
	"github.com/okamyuji/kessai/web/templates"
)

// Detail GET /admin/payments/{payment_id}
func (d *Deps) Detail(w http.ResponseWriter, r *http.Request) {
	p, err := d.Queries.GetPayment(r.Context(), r.PathValue("payment_id"))
	if errors.Is(err, pgx.ErrNoRows) {
		problem.Validation("決済が見つからない").Write(w, d.Logger)
		return
	}
	if err != nil {
		d.Logger.Error("detail: GetPayment", "err", err)
		problem.Internal("詳細取得失敗").Write(w, d.Logger)
		return
	}
	detail, err := d.loadDetail(r.Context(), p)
	if err != nil {
		d.Logger.Error("detail: 関連記録の取得失敗", "err", err)
		problem.Internal("詳細取得失敗").Write(w, d.Logger)
		return
	}
	d.render(w, r, templates.PaymentDetailPage(d.Breaker.State(), csrfToken(r), detail))
}

// loadDetail 決済に関係する遷移履歴・台帳・イベント・監査ログを集めます。
// WebhookはPaymentIntent IDで、OutboxはそのWebhookのIDで引く。
func (d *Deps) loadDetail(ctx context.Context, p sqlc.Payment) (templates.PaymentDetail, error) {
	detail := templates.PaymentDetail{Payment: p}
	var err error
	if detail.Transitions, err = d.Queries.ListPaymentTransitions(ctx, p.ID); err != nil {
		return detail, fmt.Errorf("transitions: %w", err)
	}
	if detail.Ledger, err = d.Queries.ListLedgerByPayment(ctx, p.ID); err != nil {
		return detail, fmt.Errorf("ledger: %w", err)
	}
	if detail.Refunds, err = d.Queries.ListRefundAttemptsByPayment(ctx, p.ID); err != nil {
		return detail, fmt.Errorf("refund attempts: %w", err)
	}
	if detail.AuditLogs, err = d.Queries.ListAuditLogsBySubject(ctx, sqlc.ListAuditLogsBySubjectParams{
		SubjectType: "payment", SubjectID: p.ID,
	}); err != nil {
		return detail, fmt.Errorf("audit logs: %w", err)
	}
	if p.StripePaymentIntentID == nil {
		return detail, nil
	}
	if detail.Webhooks, err = d.Queries.ListWebhookEventsByPaymentIntent(ctx, *p.StripePaymentIntentID); err != nil {
		return detail, fmt.Errorf("webhooks: %w", err)
	}
	ids := make([]string, len(detail.Webhooks))
	for i, wh := range detail.Webhooks {
		ids[i] = wh.ID
	}
	if detail.Outbox, err = d.Queries.ListOutboxEventsByWebhookEventIDs(ctx, ids); err != nil {
		return detail, fmt.Errorf("outbox: %w", err)
	}
	return detail, nil
}
