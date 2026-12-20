package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/okamyuji/kessai/internal/ledger"
	"github.com/okamyuji/kessai/internal/payment"
	"github.com/okamyuji/kessai/internal/payment/statemachine"
	"github.com/okamyuji/kessai/internal/payment/stripeclient"
	"github.com/okamyuji/kessai/internal/platform/money"
	"github.com/okamyuji/kessai/internal/platform/sqlc"
)

// refundResolveAfter 送信前の試行をStripeの返金一覧と照合するまでの待ち時間。
// stripe-goは1回80秒のHTTPタイムアウトで既定2回まで再試行し、その間に最大5秒待つので、
// 1回の送信は最長で約250秒続く。送信中の試行を一覧にないと判定しないよう、十分に長くとる
const refundResolveAfter = 10 * time.Minute

// refundReversalActor Stripeが返金を失敗にしたときの取り消しを記録する操作者
const refundReversalActor = "stripe"

// refundAttempt Stripeへ送る前に記録した返金の試行
type refundAttempt struct {
	id, paymentID, paymentIntentID, reason string
	seq                                    int
	amount                                 money.JPY
}

// ExecuteRefund 業務ロジック本体。テストからも直接呼べる。
// 手順: (1) 決済をロックし、超過を検証して試行を送信前で記録、(2) 試行IDを付けてStripeへRefund、
// (3) 応答のstatusに合わせて試行を確定する。記帳するのはStripeで成功した返金だけで、処理中の返金は記帳せずに残す。
func (d *Deps) ExecuteRefund(ctx context.Context, paymentID string, amount money.JPY, reason, adminID string) (*RefundResult, error) {
	return d.executeRefund(ctx, paymentID, nil, amount, reason, adminID)
}

// executeRefund shownがnilでなければ、返金累計がshownと異なるときにErrRefundedChangedを返します。
// 確定していない試行があれば、先にStripeの今の状態と照合します。成功していれば画面の返金累計が古くなったので
// ErrRefundedChanged、処理中ならErrRefundProcessingで止め、失敗していれば新しい試行を記録します。
func (d *Deps) executeRefund(ctx context.Context, paymentID string, shown *int64, amount money.JPY, reason, adminID string) (*RefundResult, error) {
	// 試行を記録した後にブラウザが切れても、Stripeの応答を受けてDBへ記録し終えるまで続ける
	ctx = context.WithoutCancel(ctx)
	att, openID, err := d.reserveRefund(ctx, paymentID, shown, amount, reason, adminID)
	if err != nil {
		return nil, err
	}
	if openID != "" {
		status, err := d.resolveOpenAttempt(ctx, openID)
		if err != nil {
			return nil, err
		}
		switch status {
		case sqlc.RefundAttemptStatusSucceeded:
			return nil, ErrRefundedChanged
		case sqlc.RefundAttemptStatusProcessing:
			return nil, ErrRefundProcessing
		}
		if att, openID, err = d.reserveRefund(ctx, paymentID, shown, amount, reason, adminID); err != nil {
			return nil, err
		}
		if openID != "" {
			return nil, ErrRefundInProgress
		}
	}
	return d.sendRefund(ctx, att)
}

// reserveRefund 決済をロックし、返金できるかを確かめて試行を送信前で記録します。
// 確定していない試行があり、送信中でなければ、記録せずにその試行のIDを2つ目の戻り値で返します。
func (d *Deps) reserveRefund(ctx context.Context, paymentID string, shown *int64, amount money.JPY, reason, adminID string) (*refundAttempt, string, error) {
	tx, err := d.Store.StartTx(ctx)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := tx.Queries()
	pay, err := lockRefundablePayment(ctx, q, paymentID)
	if err != nil {
		return nil, "", err
	}
	if openID, err := openAttempt(ctx, q, paymentID); openID != "" || err != nil {
		return nil, openID, err
	}
	if err := checkRefundable(pay, shown, amount); err != nil {
		return nil, "", err
	}
	seq, err := q.NextRefundSeq(ctx, paymentID)
	if err != nil {
		return nil, "", err
	}
	att := &refundAttempt{
		id: d.IDs.New(), paymentID: paymentID, paymentIntentID: *pay.StripePaymentIntentID,
		reason: reason, seq: int(seq), amount: amount,
	}
	if err := q.InsertRefundAttempt(ctx, sqlc.InsertRefundAttemptParams{
		ID: att.id, PaymentID: paymentID, Seq: seq, AmountJpy: amount.Int64(), Reason: reason, Actor: adminID,
	}); err != nil {
		return nil, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, "", err
	}
	return att, "", nil
}

func lockRefundablePayment(ctx context.Context, q *sqlc.Queries, paymentID string) (sqlc.LockPaymentForRefundRow, error) {
	pay, err := q.LockPaymentForRefund(ctx, paymentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return pay, ErrPaymentNotFound
	}
	if err == nil && pay.StripePaymentIntentID == nil {
		err = errors.New("admin: PaymentIntent未設定")
	}
	return pay, err
}

// openAttempt 確定していない試行を調べます。送信中の可能性があればErrRefundInProgress、
// そうでなければその試行のIDを返します。確定していない試行がなければ空です。
func openAttempt(ctx context.Context, q *sqlc.Queries, paymentID string) (string, error) {
	open, err := q.GetOpenRefundAttempt(ctx, sqlc.GetOpenRefundAttemptParams{
		PaymentID: paymentID, WaitSeconds: refundResolveAfter.Seconds(),
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case open.InFlight:
		return "", ErrRefundInProgress
	}
	return open.ID, nil
}

// checkRefundable 状態が返金を許すか、画面の返金累計が今と同じか、返金額が残額以内かを確かめます
func checkRefundable(pay sqlc.LockPaymentForRefundRow, shown *int64, amount money.JPY) error {
	state := statemachine.State(pay.State)
	// 遷移表では部分返金と全額返金が同じ状態で許されるので、片方で判定する
	if !statemachine.IsAllowed(state, statemachine.EventRefundPartial) {
		return statemachine.ErrInvalidTransition
	}
	if shown != nil && pay.RefundedJpy != *shown {
		return ErrRefundedChanged
	}
	if amount.Int64() > pay.AmountJpy-pay.RefundedJpy {
		return ErrExceedsAmount
	}
	return nil
}

// sendRefund 試行IDを付けてStripeへ返金を送り、応答のstatusに合わせて試行を確定します。
// Stripeが返金を作らなかったと分かるときは試行を失敗にします。分からないときは送信前のまま残し、
// 待ち時間の後の操作でresolveOpenAttemptが照合します。
func (d *Deps) sendRefund(ctx context.Context, att *refundAttempt) (*RefundResult, error) {
	observedAt, err := d.dbClock(ctx)
	if err != nil {
		return nil, err
	}
	rf, err := d.Stripe.Refund(ctx, stripeclient.RefundRequest{
		IdempotencyMaster: att.paymentID,
		PaymentIntentID:   att.paymentIntentID,
		Amount:            att.amount,
		RefundSeq:         att.seq,
		Reason:            att.reason,
		AttemptID:         att.id,
	})
	if err != nil {
		if stripeclient.Rejected(err) {
			_, _, markErr := d.applyStripeStatus(ctx, att.id, ObservedRefund{ObservedAt: observedAt})
			return nil, errors.Join(err, markErr)
		}
		d.Logger.Error("Stripeの返金の結果が分からない", "payment_id", att.paymentID, "attempt_id", att.id, "err", err)
		return nil, fmt.Errorf("%w: %w", ErrRefundOutcomeUnknown, err)
	}
	res, status, err := d.applyStripeStatus(ctx, att.id, ObservedRefund{Refund: rf, ObservedAt: observedAt})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRefundNotRecorded, err)
	}
	if status == sqlc.RefundAttemptStatusFailed {
		return nil, ErrRefundFailedAtStripe
	}
	return res, nil
}

// resolveOpenAttempt 確定していない試行をStripeの今の状態に合わせ、確定後の試行の状態を返します。
// 返金IDが分かっていればその返金を、分からなければ返金一覧から試行IDの返金を探します。
// 一覧になければStripeは返金を作っていないので、試行を失敗にします。
func (d *Deps) resolveOpenAttempt(ctx context.Context, attemptID string) (sqlc.RefundAttemptStatus, error) {
	att, err := d.Queries.GetRefundAttempt(ctx, attemptID)
	if err != nil {
		return "", err
	}
	observedAt, err := d.dbClock(ctx)
	if err != nil {
		return "", err
	}
	rf, err := d.findStripeRefund(ctx, att)
	if err != nil {
		return "", err
	}
	_, next, err := d.applyStripeStatus(ctx, attemptID, ObservedRefund{Refund: rf, ObservedAt: observedAt})
	return next, err
}

func (d *Deps) findStripeRefund(ctx context.Context, att sqlc.GetRefundAttemptRow) (*stripeclient.Refund, error) {
	if att.StripeRefundID != nil {
		return d.Stripe.GetRefund(ctx, *att.StripeRefundID)
	}
	pay, err := d.Queries.GetPayment(ctx, att.PaymentID)
	if err != nil {
		return nil, err
	}
	if pay.StripePaymentIntentID == nil {
		return nil, errors.New("admin: PaymentIntent未設定")
	}
	refunds, err := d.Stripe.ListRefunds(ctx, *pay.StripePaymentIntentID)
	if err != nil {
		return nil, err
	}
	for _, rf := range refunds {
		if rf.AttemptID == att.ID {
			return &rf, nil
		}
	}
	return nil, nil
}

// ObservedRefund Stripeから読んだ返金と、読み始める前のDBの時刻。Refundがnilなら、Stripeが返金を作らなかったことを表す
type ObservedRefund struct {
	Refund     *stripeclient.Refund
	ObservedAt time.Time
}

func (d *Deps) dbClock(ctx context.Context) (time.Time, error) {
	now, err := d.Queries.DBClock(ctx)
	return now.Time, err
}

// SyncRefund Webhookで知らされた返金を、Stripeから今の状態を読み直して試行に反映します。
// Webhookは届く順が入れ替わるので、イベントの中身は使いません。管理画面から送っていない返金は対象外です。
func (d *Deps) SyncRefund(ctx context.Context, stripeRefundID string) error {
	obs, err := d.ObserveRefund(ctx, stripeRefundID)
	if err != nil {
		return err
	}
	return d.ApplyObserved(ctx, obs)
}

// ObserveRefund Stripeから返金の今の状態を読みます。DBは時刻を読むだけなので、トランザクションの外で呼べます
func (d *Deps) ObserveRefund(ctx context.Context, stripeRefundID string) (*ObservedRefund, error) {
	observedAt, err := d.dbClock(ctx)
	if err != nil {
		return nil, err
	}
	rf, err := d.Stripe.GetRefund(ctx, stripeRefundID)
	if err != nil {
		return nil, err
	}
	return &ObservedRefund{Refund: rf, ObservedAt: observedAt}, nil
}

// FetchRefund Outboxの準備で返金を読みます。結果はApplyPreparedへ渡ります
func (d *Deps) FetchRefund(ctx context.Context, stripeRefundID string) (any, error) {
	obs, err := d.ObserveRefund(ctx, stripeRefundID)
	if err != nil {
		return nil, err
	}
	return obs, nil
}

// ApplyObserved ObserveRefundで読んだ返金を、新しいトランザクションで返金の試行に反映します
func (d *Deps) ApplyObserved(ctx context.Context, obs *ObservedRefund) error {
	tx, err := d.Store.StartTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := d.ApplyPrepared(ctx, tx, obs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ApplyPrepared FetchRefundで読んだ返金を、試行IDで返金の試行にtxの中で反映します。
// Outboxのリレーは自分のトランザクションを渡すので、同じバッチで決済の行をロックしていても待ち合いません
func (d *Deps) ApplyPrepared(ctx context.Context, tx payment.TxStore, prepared any) error {
	obs, ok := prepared.(*ObservedRefund)
	if !ok || obs == nil || obs.Refund == nil {
		return errors.New("admin: 返金を読んでいない")
	}
	rf := obs.Refund
	if rf.AttemptID == "" {
		d.Logger.Info("管理画面から送っていない返金のため反映しない", "stripe_refund_id", rf.ID)
		return nil
	}
	att, err := tx.Queries().GetRefundAttempt(ctx, rf.AttemptID)
	if errors.Is(err, pgx.ErrNoRows) {
		d.Logger.Warn("返金の試行が見つからない", "stripe_refund_id", rf.ID, "attempt_id", rf.AttemptID)
		return nil
	}
	if err != nil {
		return err
	}
	_, _, err = d.applyInTx(ctx, tx, att.ID, *obs)
	return err
}

// attemptStatusFor Stripeの返金のstatusに対応する試行の状態。返金IDも空なら、Stripeが返金を作らなかったことを表す。
// Stripeの文書ではstatusはnullになりうるので、返金IDがあってstatusが空なら処理中として扱う
func attemptStatusFor(stripeRefundID, stripeStatus string) (sqlc.RefundAttemptStatus, error) {
	if stripeRefundID == "" {
		return sqlc.RefundAttemptStatusFailed, nil
	}
	switch stripeStatus {
	case "succeeded":
		return sqlc.RefundAttemptStatusSucceeded, nil
	case "pending", "requires_action", "":
		return sqlc.RefundAttemptStatusProcessing, nil
	case "failed", "canceled":
		return sqlc.RefundAttemptStatusFailed, nil
	}
	return "", fmt.Errorf("admin: 未知の返金のstatus %q", stripeStatus)
}

// applyStripeStatus 新しいトランザクションでapplyInTxを行います
func (d *Deps) applyStripeStatus(ctx context.Context, attemptID string, obs ObservedRefund) (*RefundResult, sqlc.RefundAttemptStatus, error) {
	tx, err := d.Store.StartTx(ctx)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	res, target, err := d.applyInTx(ctx, tx, attemptID, obs)
	if err != nil {
		return nil, "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, "", err
	}
	return res, target, nil
}

// applyInTx 試行をStripeの返金のstatusに合わせます。記帳するのはsucceededの間だけで、
// 記帳済みの返金がsucceededでなくなれば逆仕訳で取り消します。失敗にした試行は、返金IDの無いものを除いて終わりの状態なので変えません。
// 反映済みのstatusより前に読み始めたstatusは古いので反映しません。作成の応答は作成時点のstatusで、
// 冪等キーの再試行にもStripeは最初の応答を返すため、先に届いたWebhookの記帳を取り消さないようにするためです。
// 決済と試行をロックし、試行の更新・記帳・返金累計・状態遷移・監査ログをtxの中で書きます。
func (d *Deps) applyInTx(ctx context.Context, tx payment.TxStore, attemptID string, obs ObservedRefund) (*RefundResult, sqlc.RefundAttemptStatus, error) {
	var stripeRefundID, stripeStatus string
	if obs.Refund != nil {
		stripeRefundID, stripeStatus = obs.Refund.ID, obs.Refund.Status
	}
	target, err := attemptStatusFor(stripeRefundID, stripeStatus)
	if err != nil {
		return nil, "", err
	}
	q := tx.Queries()
	pay, att, err := d.lockAttempt(ctx, q, attemptID)
	if err != nil {
		return nil, "", err
	}
	if obs.Refund != nil {
		if err := matchAttempt(att, pay, obs.Refund); err != nil {
			return nil, "", err
		}
	}
	if d.keepAttempt(att, obs) {
		target = att.Status
	} else {
		if stripeRefundID != "" {
			att.StripeRefundID = &stripeRefundID
		}
		if err := d.moveAttempt(ctx, tx, att, target, stripeStatus, obs.ObservedAt); err != nil {
			return nil, "", err
		}
	}
	cur, err := q.GetPayment(ctx, att.PaymentID)
	if err != nil {
		return nil, "", err
	}
	var ref string
	if att.StripeRefundID != nil {
		ref = *att.StripeRefundID
	}
	return &RefundResult{
		PaymentID: att.PaymentID, State: string(cur.State), RefundedJPY: cur.RefundedJpy, StripeRef: ref,
		Processing: target == sqlc.RefundAttemptStatusProcessing,
	}, target, nil
}

// keepAttempt 読んだstatusを反映せずに試行を今のまま残すか。終わりの状態の失敗と、反映済みより古い読み取りは反映しない
func (d *Deps) keepAttempt(att sqlc.LockRefundAttemptRow, obs ObservedRefund) bool {
	switch {
	// 返金IDの無い失敗は「一覧になかった」という判定なので、送信が照合より遅れて届けば、試行IDの合う実在の返金で確定し直す
	case att.Status == sqlc.RefundAttemptStatusFailed && (att.StripeRefundID != nil || obs.Refund == nil):
		return true
	case att.StripeObservedAt.Valid && obs.ObservedAt.Before(att.StripeObservedAt.Time):
		d.Logger.Info("反映済みより古い返金のstatusのため反映しない", "attempt_id", att.ID)
		return true
	}
	return false
}

// matchAttempt Stripeの返金が試行のものかを、返金ID・PaymentIntent・金額で確かめます。
// メタデータの試行IDは書き換えられるので、それだけで別の返金を試行の結果として記帳しないようにします
func matchAttempt(att sqlc.LockRefundAttemptRow, pay sqlc.LockPaymentForRefundRow, rf *stripeclient.Refund) error {
	switch {
	case att.StripeRefundID != nil && *att.StripeRefundID != rf.ID:
		return fmt.Errorf("admin: 試行 %s の返金IDが一致しない: %s != %s", att.ID, *att.StripeRefundID, rf.ID)
	case rf.PaymentIntentID != *pay.StripePaymentIntentID:
		return fmt.Errorf("admin: 試行 %s の返金 %s のPaymentIntentが一致しない", att.ID, rf.ID)
	case rf.AmountJPY != att.AmountJpy:
		return fmt.Errorf("admin: 試行 %s の返金 %s の金額が一致しない: %d != %d", att.ID, rf.ID, rf.AmountJPY, att.AmountJpy)
	}
	return nil
}

// lockAttempt reserveRefundと同じく決済を先にロックしてから試行をロックします。決済の状態を読んでから遷移を書くまでに、
// 同じ決済の別の試行の確定や新しい試行の記録が割り込まないようにするためです
func (d *Deps) lockAttempt(ctx context.Context, q *sqlc.Queries, attemptID string) (sqlc.LockPaymentForRefundRow, sqlc.LockRefundAttemptRow, error) {
	pre, err := q.GetRefundAttempt(ctx, attemptID)
	if err != nil {
		return sqlc.LockPaymentForRefundRow{}, sqlc.LockRefundAttemptRow{}, err
	}
	pay, err := lockRefundablePayment(ctx, q, pre.PaymentID)
	if err != nil {
		return pay, sqlc.LockRefundAttemptRow{}, err
	}
	att, err := q.LockRefundAttempt(ctx, attemptID)
	return pay, att, err
}

// moveAttempt 試行の状態をtargetへ移し、記帳の有無が変わるときは記帳か取り消しを書きます
func (d *Deps) moveAttempt(ctx context.Context, tx payment.TxStore, att sqlc.LockRefundAttemptRow, target sqlc.RefundAttemptStatus, stripeStatus string, observedAt time.Time) error {
	wasBooked := att.Status == sqlc.RefundAttemptStatusSucceeded
	booked := target == sqlc.RefundAttemptStatusSucceeded
	switch {
	case !wasBooked && booked:
		if err := d.bookRefund(ctx, tx, att); err != nil {
			return err
		}
	case wasBooked && !booked:
		if err := d.reverseRefund(ctx, tx, att); err != nil {
			return err
		}
	}
	return tx.Queries().UpdateRefundAttempt(ctx, sqlc.UpdateRefundAttemptParams{
		ID: att.ID, Status: target, StripeRefundID: att.StripeRefundID, StripeStatus: nonEmpty(stripeStatus),
		StripeObservedAt: pgtype.Timestamptz{Time: observedAt, Valid: true},
	})
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// bookRefund 台帳記帳・refunded_jpy加算・状態遷移・監査ログをtxの中で書きます
func (d *Deps) bookRefund(ctx context.Context, tx payment.TxStore, att sqlc.LockRefundAttemptRow) error {
	q := tx.Queries()
	amount, err := money.New(att.AmountJpy)
	if err != nil {
		return err
	}
	seqs, err := q.NextRefundTransferSeqs(ctx, att.PaymentID)
	if err != nil {
		return err
	}
	transfer, err := ledger.BuildRefundTransfer(att.PaymentID, int(seqs.RefundSeq), amount)
	if err != nil {
		return err
	}
	upd, err := d.writeRefundTransfer(ctx, q, transfer, att.PaymentID, att.AmountJpy)
	if err != nil {
		return err
	}
	// 状態遷移: 累計=全額 → RefundFull、それ以外 → RefundPartial
	event := statemachine.EventRefundPartial
	if upd.RefundedJpy == upd.AmountJpy {
		event = statemachine.EventRefundFull
	}
	if _, err := d.UseCase.ApplyEvent(ctx, tx, att.PaymentID, att.Actor, event); err != nil {
		return err
	}
	return d.auditRefund(ctx, q, att, att.Actor, "refund")
}

// reverseRefund 記帳済みの返金をStripeが成功でなくしたときに、逆仕訳・refunded_jpy減算・状態遷移・監査ログを書きます
func (d *Deps) reverseRefund(ctx context.Context, tx payment.TxStore, att sqlc.LockRefundAttemptRow) error {
	q := tx.Queries()
	amount, err := money.New(att.AmountJpy)
	if err != nil {
		return err
	}
	seqs, err := q.NextRefundTransferSeqs(ctx, att.PaymentID)
	if err != nil {
		return err
	}
	transfer, err := ledger.BuildRefundReversalTransfer(att.PaymentID, int(seqs.ReversalSeq), amount)
	if err != nil {
		return err
	}
	upd, err := d.writeRefundTransfer(ctx, q, transfer, att.PaymentID, -att.AmountJpy)
	if err != nil {
		return err
	}
	event := statemachine.EventRefundRevertPartial
	if upd.RefundedJpy == 0 {
		event = statemachine.EventRefundRevertAll
	}
	if _, err := d.UseCase.ApplyEvent(ctx, tx, att.PaymentID, refundReversalActor, event); err != nil {
		return err
	}
	return d.auditRefund(ctx, q, att, refundReversalActor, "refund_reversal")
}

// writeRefundTransfer 仕訳を書き、返金累計をdeltaだけ動かします。同じ取引IDの行があれば二重記帳なのでエラーにします
func (d *Deps) writeRefundTransfer(ctx context.Context, q *sqlc.Queries, transfer ledger.Transfer, paymentID string, delta int64) (sqlc.AddRefundedAmountRow, error) {
	inserted, err := d.writeTransfer(ctx, q, transfer)
	if err != nil {
		return sqlc.AddRefundedAmountRow{}, err
	}
	if !inserted {
		return sqlc.AddRefundedAmountRow{}, fmt.Errorf("admin: 返金の台帳行が既にある: %s", transfer.ID)
	}
	return q.AddRefundedAmount(ctx, sqlc.AddRefundedAmountParams{ID: paymentID, RefundedJpy: delta})
}

func (d *Deps) auditRefund(ctx context.Context, q *sqlc.Queries, att sqlc.LockRefundAttemptRow, actor, action string) error {
	detail, _ := json.Marshal(map[string]any{
		"amount_jpy": att.AmountJpy, "reason": att.Reason, "stripe_refund_id": att.StripeRefundID,
		"refund_attempt_id": att.ID,
	})
	return q.InsertAuditLog(ctx, sqlc.InsertAuditLogParams{
		ID: d.IDs.New(), Actor: actor, Action: action,
		SubjectType: "payment", SubjectID: att.PaymentID, Detail: detail,
	})
}
