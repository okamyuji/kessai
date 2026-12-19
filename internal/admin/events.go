package admin

import (
	"net/http"

	"github.com/okamyuji/kessai/internal/platform/problem"
	"github.com/okamyuji/kessai/web/templates"
)

// eventLogLimit イベントログ画面に出す各イベントの件数（新しい順）
const eventLogLimit = 50

// EventLog GET /admin/events
// htmxの再取得（SSE通知を受けたとき）には、パネルとヘッダのブレーカー表示だけを返します。
func (d *Deps) EventLog(w http.ResponseWriter, r *http.Request) {
	webhooks, err := d.Queries.ListWebhookEvents(r.Context(), eventLogLimit)
	if err != nil {
		d.Logger.Error("event log: webhooks", "err", err)
		problem.Internal("イベント取得失敗").Write(w, d.Logger)
		return
	}
	outbox, err := d.Queries.ListOutboxEvents(r.Context(), eventLogLimit)
	if err != nil {
		d.Logger.Error("event log: outbox", "err", err)
		problem.Internal("イベント取得失敗").Write(w, d.Logger)
		return
	}
	if isHTMX(r) {
		d.render(w, r, templates.EventLogRefresh(d.Breaker.State(), webhooks, outbox))
		return
	}
	d.render(w, r, templates.EventLogPage(d.Breaker.State(), csrfToken(r), webhooks, outbox))
}
