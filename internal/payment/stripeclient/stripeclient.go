// Package stripeclient Stripe APIとの薄いアダプタです。
// - Circuit Breakerで外部呼び出しを保護（ADR-0010）
// - 冪等性キーはStripeのIdempotency-Keyヘッダに引き継ぎ（ADR-0007）
// - stripe-go v87 の新API（stripe.NewClient + V1系サービス）を使います
// カード情報は取り扱いません。PaymentIntent作成のみで、確認はブラウザ側のStripe.jsが行います。
package stripeclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	stripe "github.com/stripe/stripe-go/v87"

	"github.com/okamyuji/kessai/internal/payment/idempotency"
	"github.com/okamyuji/kessai/internal/platform/breaker"
	"github.com/okamyuji/kessai/internal/platform/money"
)

// Client Stripe操作の公開インターフェース。テストでは差し替え可能にします。
type Client interface {
	CreatePaymentIntent(ctx context.Context, req CreateIntentRequest) (*Intent, error)
	CapturePaymentIntent(ctx context.Context, req CaptureRequest) (*Intent, error)
	// RetrievePaymentIntent 保存しないclient_secretを、表示のたびにStripeから取り直します
	RetrievePaymentIntent(ctx context.Context, id string) (*Intent, error)
	Refund(ctx context.Context, req RefundRequest) (*Refund, error)
	// ListRefunds PaymentIntentの返金をすべてのページから読みます
	ListRefunds(ctx context.Context, paymentIntentID string) ([]Refund, error)
	// GetRefund 返金の今の状態を読みます。Webhookは順序が入れ替わるので、イベントの中身でなくこちらを使う
	GetRefund(ctx context.Context, id string) (*Refund, error)
}

// CreateIntentRequest PaymentIntent作成に必要な情報
type CreateIntentRequest struct {
	IdempotencyMaster string
	Amount            money.JPY
	CaptureMode       string // "manual" or "auto"
	Description       string
}

// CaptureRequest 手動キャプチャの入力
type CaptureRequest struct {
	IdempotencyMaster string
	PaymentIntentID   string
	Amount            money.JPY
}

// RefundRequest 返金の入力
type RefundRequest struct {
	IdempotencyMaster string
	PaymentIntentID   string
	Amount            money.JPY
	RefundSeq         int
	Reason            string
	// AttemptID 返金の試行ID。メタデータで送り、結果が分からないときに返金一覧と照合する
	AttemptID string
}

// Intent Stripe PaymentIntentの必要な情報だけを抜き出したビュー
type Intent struct {
	ID           string
	ClientSecret string
	Status       string
	AmountJPY    int64
}

// Refund Stripe Refundの必要な情報だけを抜き出したビュー
type Refund struct {
	ID              string
	Status          string
	AmountJPY       int64
	PaymentIntentID string
	AttemptID       string
}

// attemptMetadataKey 返金の試行IDを入れるStripeのメタデータのキー
const attemptMetadataKey = "kessai_refund_attempt_id"

// ErrPSPUnavailable Circuit BreakerがopenでStripeを呼べない
var ErrPSPUnavailable = errors.New("stripeclient: PSPが一時的に利用不能")

// realClient 実際のstripe-go呼び出し
type realClient struct {
	api *stripe.Client
	br  *breaker.Breaker
}

// stripe-goの既定ロガーは402以外のエラー応答をstderrに書き、client_secret以外の購入者の情報を伏せない。
// 同じエラーはwithoutIntentsで伏せた形でアプリのログに残るので、SDK自身のログは止める。
func init() { stripe.DefaultLeveledLogger = &stripe.LeveledLogger{Level: stripe.LevelNull} }

// New APIキーとBreakerからClientを構築します
func New(secretKey string, br *breaker.Breaker) Client {
	return &realClient{api: stripe.NewClient(secretKey), br: br}
}

// NewWithBackend APIキー・Backends（stripe-mock等のカスタムエンドポイント）・BreakerからClientを構築します
func NewWithBackend(secretKey string, backends *stripe.Backends, br *breaker.Breaker) Client {
	return &realClient{api: stripe.NewClient(secretKey, stripe.WithBackends(backends)), br: br}
}

func (c *realClient) CreatePaymentIntent(ctx context.Context, req CreateIntentRequest) (*Intent, error) {
	permit, err := c.br.Allow()
	if err != nil {
		return nil, ErrPSPUnavailable
	}
	derived, err := idempotency.Derive(req.IdempotencyMaster, idempotency.OpCreate, 0)
	if err != nil {
		permit.Ignore()
		return nil, fmt.Errorf("stripeclient: idempotency: %w", err)
	}
	amount := req.Amount.Int64()
	params := &stripe.PaymentIntentCreateParams{
		Amount:                    &amount,
		Currency:                  stripe.String(string(stripe.CurrencyJPY)),
		AllowedPaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		Description:               stripe.String(req.Description),
	}
	if req.CaptureMode == "manual" {
		params.CaptureMethod = stripe.String(string(stripe.PaymentIntentCaptureMethodManual))
	}
	params.SetIdempotencyKey(derived)
	pi, err := c.api.V1PaymentIntents.Create(ctx, params)
	report(permit, err)
	if err != nil {
		return nil, fmt.Errorf("stripeclient: PaymentIntent作成失敗: %w", withoutIntents(err))
	}
	return intentFromStripe(pi), nil
}

func (c *realClient) CapturePaymentIntent(ctx context.Context, req CaptureRequest) (*Intent, error) {
	permit, err := c.br.Allow()
	if err != nil {
		return nil, ErrPSPUnavailable
	}
	derived, err := idempotency.Derive(req.IdempotencyMaster, idempotency.OpCapture, 0)
	if err != nil {
		permit.Ignore()
		return nil, fmt.Errorf("stripeclient: idempotency: %w", err)
	}
	amount := req.Amount.Int64()
	params := &stripe.PaymentIntentCaptureParams{AmountToCapture: &amount}
	params.SetIdempotencyKey(derived)
	pi, err := c.api.V1PaymentIntents.Capture(ctx, req.PaymentIntentID, params)
	report(permit, err)
	if err != nil {
		return nil, fmt.Errorf("stripeclient: Capture失敗: %w", withoutIntents(err))
	}
	return intentFromStripe(pi), nil
}

func (c *realClient) RetrievePaymentIntent(ctx context.Context, id string) (*Intent, error) {
	permit, err := c.br.Allow()
	if err != nil {
		return nil, ErrPSPUnavailable
	}
	pi, err := c.api.V1PaymentIntents.Retrieve(ctx, id, nil)
	report(permit, err)
	if err != nil {
		return nil, fmt.Errorf("stripeclient: PaymentIntent取得失敗: %w", withoutIntents(err))
	}
	return intentFromStripe(pi), nil
}

// stripeRefundReason Stripeのreasonはenum（duplicate/fraudulent/requested_by_customer）限定のため、
// 有効値のみ渡し、それ以外の自由記述はnil（フィールド省略）にする。自由記述の理由はaudit_logs側に残る。
func stripeRefundReason(reason string) *string {
	switch reason {
	case string(stripe.RefundReasonDuplicate),
		string(stripe.RefundReasonFraudulent),
		string(stripe.RefundReasonRequestedByCustomer):
		return stripe.String(reason)
	}
	return nil
}

func (c *realClient) Refund(ctx context.Context, req RefundRequest) (*Refund, error) {
	permit, err := c.br.Allow()
	if err != nil {
		return nil, ErrPSPUnavailable
	}
	derived, err := idempotency.Derive(req.IdempotencyMaster, idempotency.OpRefund, req.RefundSeq)
	if err != nil {
		permit.Ignore()
		return nil, fmt.Errorf("stripeclient: idempotency: %w", err)
	}
	amount := req.Amount.Int64()
	params := &stripe.RefundCreateParams{
		PaymentIntent: stripe.String(req.PaymentIntentID),
		Amount:        &amount,
		Reason:        stripeRefundReason(req.Reason),
	}
	if req.AttemptID != "" {
		params.AddMetadata(attemptMetadataKey, req.AttemptID)
	}
	params.SetIdempotencyKey(derived)
	rf, err := c.api.V1Refunds.Create(ctx, params)
	report(permit, err)
	if err != nil {
		return nil, fmt.Errorf("stripeclient: Refund失敗: %w", withoutIntents(err))
	}
	v := refundFromStripe(rf)
	return &v, nil
}

func (c *realClient) ListRefunds(ctx context.Context, paymentIntentID string) ([]Refund, error) {
	permit, err := c.br.Allow()
	if err != nil {
		return nil, ErrPSPUnavailable
	}
	var out []Refund
	for rf, err := range c.api.V1Refunds.List(ctx, &stripe.RefundListParams{PaymentIntent: stripe.String(paymentIntentID)}).All(ctx) {
		if err != nil {
			report(permit, err)
			return nil, fmt.Errorf("stripeclient: 返金一覧の取得失敗: %w", withoutIntents(err))
		}
		out = append(out, refundFromStripe(rf))
	}
	report(permit, nil)
	return out, nil
}

func (c *realClient) GetRefund(ctx context.Context, id string) (*Refund, error) {
	permit, err := c.br.Allow()
	if err != nil {
		return nil, ErrPSPUnavailable
	}
	rf, err := c.api.V1Refunds.Retrieve(ctx, id, nil)
	report(permit, err)
	if err != nil {
		return nil, fmt.Errorf("stripeclient: 返金の取得失敗: %w", withoutIntents(err))
	}
	v := refundFromStripe(rf)
	return &v, nil
}

func refundFromStripe(rf *stripe.Refund) Refund {
	return Refund{
		ID:              rf.ID,
		Status:          string(rf.Status),
		AmountJPY:       rf.Amount,
		PaymentIntentID: piIDFrom(rf.PaymentIntent),
		AttemptID:       rf.Metadata[attemptMetadataKey],
	}
}

// Rejected Stripeが返金を作らなかったと分かるエラーのときにtrueを返します。
// ブレーカーが開いていて送らなかったときと、Stripeが4xxで断ったときです。
// 409（同じキーの要求が処理中）、429（回数制限）、冪等キーの不一致は、stripe-goが再試行する前の送信や
// 先に送った要求が成功している場合があるので含めません。
// 5xx、通信の失敗、取り消しは、Stripeが処理したかどうか分からないので含めません。
func Rejected(err error) bool {
	if errors.Is(err, ErrPSPUnavailable) {
		return true
	}
	var se *stripe.Error
	if !errors.As(err, &se) || se.Type == stripe.ErrorTypeIdempotency {
		return false
	}
	switch se.HTTPStatusCode {
	case http.StatusConflict, http.StatusTooManyRequests:
		return false
	}
	return se.HTTPStatusCode >= 400 && se.HTTPStatusCode < 500
}

// withoutIntents Stripeのエラーから、client_secretを含むPaymentIntentとSetupIntent、購入者の情報を含むPaymentMethodとSourceを外した写しを返します。
// stripe.ErrorのError()は構造体全体をJSONで書き出すので、そのまま包むとログにclient_secretが出ます。
func withoutIntents(err error) error {
	var se *stripe.Error
	if !errors.As(err, &se) {
		return err
	}
	cp := *se
	cp.PaymentIntent, cp.SetupIntent, cp.PaymentMethod, cp.Source = nil, nil, nil, nil
	return &cp
}

// report Stripe呼び出しの結果をブレーカーへ報告します。
// 4xx（429を除く）はStripeが正常に応答した要求の誤りなので成功に数えます。
// 429はStripeが控えるよう求めている合図なので失敗に数えます。
// 呼び出し側の取り消しはStripeの状態を表さないので数えません。
func report(permit *breaker.Permit, err error) {
	var se *stripe.Error
	switch {
	case err == nil:
		permit.Success()
	case errors.Is(err, context.Canceled):
		permit.Ignore()
	case errors.As(err, &se) && se.HTTPStatusCode >= 400 && se.HTTPStatusCode < 500 && se.HTTPStatusCode != http.StatusTooManyRequests:
		permit.Success()
	default:
		permit.Failure()
	}
}

func intentFromStripe(pi *stripe.PaymentIntent) *Intent {
	if pi == nil {
		return nil
	}
	return &Intent{
		ID:           pi.ID,
		ClientSecret: pi.ClientSecret,
		Status:       string(pi.Status),
		AmountJPY:    pi.Amount,
	}
}

func piIDFrom(pi *stripe.PaymentIntent) string {
	if pi == nil {
		return ""
	}
	return pi.ID
}
