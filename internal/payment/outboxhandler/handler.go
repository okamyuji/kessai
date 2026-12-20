// Package outboxhandler Outboxイベントを状態遷移と複式簿記記帳に変換します。
// Stripeイベント種別と遷移イベントの対応表は docs/03-basic-design.md 2.1.1節に定義。
package outboxhandler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	stripe "github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/ledger"
	"github.com/okamyuji/kessai/internal/outbox"
	"github.com/okamyuji/kessai/internal/payment"
	"github.com/okamyuji/kessai/internal/payment/statemachine"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/idgen"
	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// Handler outbox.Handler として使えるハンドラを生成します。
type Handler struct {
	Queries *sqlc.Queries
	UseCase *payment.UseCase
	Store   payment.Store
	IDs     idgen.Generator
	Logger  *slog.Logger
	// Refunds 返金のWebhookを管理画面の返金の試行へ反映する。nilなら返金のWebhookはエラーにしてOutboxに残す
	Refunds RefundSyncer
}

// RefundSyncer Stripeの返金を今の状態で読み直して、返金の試行と台帳に反映します。
// FetchRefundはOutboxのトランザクションの外（Relay.Prepare）で呼び、ApplyPreparedはその結果をOutboxのトランザクションの中で書きます。
// 同じバッチの前のイベントが決済の行をロックしていても、同じトランザクションなので待ち合いません
type RefundSyncer interface {
	FetchRefund(ctx context.Context, stripeRefundID string) (any, error)
	ApplyPrepared(ctx context.Context, tx payment.TxStore, prepared any) error
}

// isRefundEvent 管理画面の返金の試行へ反映するイベント
func isRefundEvent(eventType string) bool {
	switch eventType {
	case "refund.created", "refund.updated", "refund.failed":
		return true
	}
	return false
}

type outboxMeta struct {
	WebhookEventID string `json:"webhook_event_id"`
	StripeEventID  string `json:"stripe_event_id"`
}

// Prepare 返金のイベントだけ、Outboxのトランザクションを開く前にStripeから返金を読みます。outbox.Relay.Prepareに渡します
func (h *Handler) Prepare(ctx context.Context, evt sqlc.PeekPendingOutboxRow) (any, error) {
	if !isRefundEvent(evt.EventType) {
		return nil, nil
	}
	var meta outboxMeta
	if err := json.Unmarshal(evt.Payload, &meta); err != nil {
		return nil, fmt.Errorf("outboxhandler: payload parse: %w", err)
	}
	event, err := findWebhookPayload(ctx, h.Queries, meta.StripeEventID)
	if err != nil {
		return nil, err
	}
	id, err := refundID(event)
	if err != nil {
		return nil, err
	}
	if h.Refunds == nil {
		return nil, fmt.Errorf("outboxhandler: 返金の反映先が未設定: %s", id)
	}
	v, err := h.Refunds.FetchRefund(ctx, id)
	if err != nil && h.retryLater(err) {
		return nil, fmt.Errorf("%w: %w", outbox.ErrRetryLater, err)
	}
	return v, err
}

// retryLater Stripeの障害や通信の失敗のように、時間を置けば読めるはずの失敗。回数で捨てると、記帳済みの返金の取り消しを反映できなくなる。
// APIキーの失効や権限の不足（401、403）も、キーを直せば読めるので待つ。待つ間は警告を出し続け、運用者が気づけるようにする
func (h *Handler) retryLater(err error) bool {
	var se *stripe.Error
	if errors.As(err, &se) && (se.HTTPStatusCode == http.StatusUnauthorized || se.HTTPStatusCode == http.StatusForbidden) {
		h.Logger.Warn("StripeのAPIキーか権限の誤りで返金を読めない。キーを直すまで返金の反映を待つ", "status", se.HTTPStatusCode)
		return true
	}
	return errors.Is(err, stripeclient.ErrPSPUnavailable) || !stripeclient.Rejected(err)
}

// New Handlerを構築します
func New(q *sqlc.Queries, uc *payment.UseCase, store payment.Store, ids idgen.Generator, logger *slog.Logger) *Handler {
	return &Handler{Queries: q, UseCase: uc, Store: store, IDs: ids, Logger: logger}
}

// Handle 1件のOutboxイベントを処理します。outbox.Relayが呼び出します。
// event_type はStripeイベント種別（例: payment_intent.succeeded）、
// payload は {"webhook_event_id":..., "stripe_event_id":...} のJSON。
func (h *Handler) Handle(ctx context.Context, tx pgx.Tx, evt sqlc.FetchPendingOutboxRow) error {
	var meta outboxMeta
	if err := json.Unmarshal(evt.Payload, &meta); err != nil {
		return fmt.Errorf("outboxhandler: payload parse: %w", err)
	}
	if err := h.process(ctx, tx, evt.EventType, meta.StripeEventID); err != nil {
		return err
	}
	if err := h.Queries.WithTx(tx).MarkWebhookProcessed(ctx, meta.WebhookEventID); err != nil {
		return fmt.Errorf("MarkWebhookProcessed: %w", err)
	}
	return nil
}

// process Stripeイベントに対応する決済の状態遷移と記帳を行います。
func (h *Handler) process(ctx context.Context, tx pgx.Tx, eventType, stripeEventID string) error {
	if isRefundEvent(eventType) {
		return h.applyRefund(ctx, tx)
	}
	payment, err := findWebhookPayload(ctx, h.Queries.WithTx(tx), stripeEventID)
	if err != nil {
		return err
	}
	// stripe event.data.object.id, event.data.object.amount 等を安全に抜く
	piID, amount, err := extractIntent(payment)
	if err != nil {
		return err
	}
	// PaymentIntent ID → 自社の payment_id
	rows, err := h.queryPaymentIDByStripe(ctx, tx, piID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		// 未知のPaymentIntent。冪等化のため成功扱いにするか、無視するかは運用判断。
		h.Logger.Warn("outboxhandler: 未知のPaymentIntent", "pi", piID)
		return nil
	}
	paymentID := rows[0]
	return h.applyByEventType(ctx, tx, paymentID, eventType, amount)
}

// findWebhookPayload Stripeイベントの本文をwebhook_eventsから探します
func findWebhookPayload(ctx context.Context, q *sqlc.Queries, stripeEventID string) (map[string]any, error) {
	raw, err := q.GetWebhookPayloadByStripeEventID(ctx, stripeEventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errors.New("outboxhandler: 対応するwebhook_event未検出")
	}
	if err != nil {
		return nil, fmt.Errorf("webhook: %w", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("payload: %w", err)
	}
	return payload, nil
}

func refundID(event map[string]any) (string, error) {
	data, _ := event["data"].(map[string]any)
	obj, _ := data["object"].(map[string]any)
	id, _ := obj["id"].(string)
	if id == "" {
		return "", errors.New("outboxhandler: 返金ID未検出")
	}
	return id, nil
}

// applyRefund Prepareで読んだ返金を返金の試行へ反映します。失敗すればエラーを返し、Outboxが再試行します
func (h *Handler) applyRefund(ctx context.Context, tx pgx.Tx) error {
	v, err := outbox.Prepared(ctx)
	if err != nil {
		return err
	}
	return h.Refunds.ApplyPrepared(ctx, &pgxTxStore{tx: tx, q: h.Queries.WithTx(tx)}, v)
}

// applyByEventType Stripeイベント種別ごとに遷移＋記帳
func (h *Handler) applyByEventType(ctx context.Context, tx pgx.Tx, paymentID, stripeType string, amount int64) error {
	txStore := &pgxTxStore{tx: tx, q: h.Queries.WithTx(tx)}
	switch stripeType {
	case "payment_intent.amount_capturable_updated":
		_, err := h.UseCase.ApplyEvent(ctx, txStore, paymentID, "webhook", statemachine.EventAuthorizeSucceeded)
		return err
	case "payment_intent.succeeded":
		// createdからの場合は AuthorizeSucceeded → Capture の連続適用
		if _, err := h.UseCase.ApplyEvent(ctx, txStore, paymentID, "webhook", statemachine.EventAuthorizeSucceeded); err != nil {
			if !errors.Is(err, statemachine.ErrInvalidTransition) {
				return err
			}
		}
		if _, err := h.UseCase.ApplyEvent(ctx, txStore, paymentID, "webhook", statemachine.EventCapture); err != nil {
			if !errors.Is(err, statemachine.ErrInvalidTransition) {
				return err
			}
		}
		return h.writeCaptureLedger(ctx, tx, paymentID, amount)
	case "payment_intent.payment_failed":
		_, err := h.UseCase.ApplyEvent(ctx, txStore, paymentID, "webhook", statemachine.EventAuthorizeFailed)
		return err
	case "payment_intent.canceled":
		_, err := h.UseCase.ApplyEvent(ctx, txStore, paymentID, "webhook", statemachine.EventCancel)
		return err
	}
	// 未対応イベントは成功扱い（Outboxに残さない）
	h.Logger.Debug("outboxhandler: 未対応イベント", "type", stripeType)
	return nil
}

// writeCaptureLedger キャプチャに対応する複式簿記エントリを1組追記
func (h *Handler) writeCaptureLedger(ctx context.Context, tx pgx.Tx, paymentID string, amountJPY int64) error {
	if amountJPY <= 0 {
		return nil
	}
	amt, err := money.New(amountJPY)
	if err != nil {
		return err
	}
	// 連番は現状1固定（複数キャプチャ未対応、部分キャプチャなし）
	transfer, err := ledger.BuildCaptureTransfer(paymentID, 1, amt)
	if err != nil {
		return err
	}
	qTx := h.Queries.WithTx(tx)
	for _, e := range []ledger.Entry{transfer.Debit, transfer.Credit} {
		if _, err := qTx.InsertLedgerEntry(ctx, sqlc.InsertLedgerEntryParams{
			ID:         h.IDs.New(),
			TransferID: e.TransferID,
			Account:    sqlc.LedgerAccount(e.Account),
			Side:       sqlc.LedgerSide(e.Side),
			AmountJpy:  e.Amount.Int64(),
			PaymentID:  e.PaymentID,
		}); err != nil {
			return fmt.Errorf("insert ledger: %w", err)
		}
	}
	return nil
}

// queryPaymentIDByStripe stripe_payment_intent_idから自社payment_idを探す
func (h *Handler) queryPaymentIDByStripe(ctx context.Context, tx pgx.Tx, piID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM payments WHERE stripe_payment_intent_id = $1 LIMIT 1`, piID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func extractIntent(payload map[string]any) (piID string, amount int64, err error) {
	// Stripeイベント: {"data":{"object":{"id":"pi_x","amount":1000}}}
	data, _ := payload["data"].(map[string]any)
	obj, _ := data["object"].(map[string]any)
	id, _ := obj["id"].(string)
	if id == "" {
		return "", 0, errors.New("outboxhandler: PaymentIntent ID未検出")
	}
	amt := int64(0)
	switch v := obj["amount"].(type) {
	case float64:
		amt = int64(v)
	case int64:
		amt = v
	}
	return id, amt, nil
}

// pgxTxStore payment.TxStore のうち Handler で使うのは Queries() のみ。
// Commit/Rollback は呼び出さない（親のTxで管理）。
type pgxTxStore struct {
	tx pgx.Tx
	q  *sqlc.Queries
}

func (t *pgxTxStore) Queries() *sqlc.Queries           { return t.q }
func (t *pgxTxStore) Commit(_ context.Context) error   { return nil }
func (t *pgxTxStore) Rollback(_ context.Context) error { return nil }

// _ payment.TxStore実装の証明
var _ payment.TxStore = (*pgxTxStore)(nil)
