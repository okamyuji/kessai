package templates

import "github.com/okamyuji/kessai/internal/platform/sqlc"

// OutboxStatusLabel Outboxイベントの処理状態の表示名。未知の値はそのまま返します。
func OutboxStatusLabel(status sqlc.OutboxStatus, retryCount int32) string {
	switch status {
	case sqlc.OutboxStatusPending:
		if retryCount > 0 {
			return "リトライ待ち"
		}
		return "未処理"
	case sqlc.OutboxStatusProcessing:
		return "処理中"
	case sqlc.OutboxStatusDone:
		return "処理済み"
	case sqlc.OutboxStatusFailed:
		return "失敗"
	}
	return string(status)
}

// WebhookStatusLabel Webhookイベントの処理状態の表示名。未知の値はそのまま返します。
func WebhookStatusLabel(status sqlc.WebhookStatus) string {
	switch status {
	case sqlc.WebhookStatusReceived:
		return "受信済み"
	case sqlc.WebhookStatusProcessed:
		return "処理済み"
	case sqlc.WebhookStatusFailed:
		return "失敗"
	}
	return string(status)
}
