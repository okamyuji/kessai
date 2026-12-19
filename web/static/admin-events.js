// イベントログ画面: SSEの通知を受けたら kessai:refresh を発火し、htmxにパネルを取り直させる。
// 通知の中身は使わない。取り直したパネルがDBの最新状態を表すため。
const source = new EventSource('/admin/events/stream');
const refresh = () => document.body.dispatchEvent(new Event('kessai:refresh'));
source.addEventListener('outbox.updated', refresh);
source.addEventListener('webhook.received', refresh);
