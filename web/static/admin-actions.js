// 管理画面の返金・キャプチャの確認ダイアログ。CSPでインラインスクリプトを禁じているので、このファイルから結び付ける。
document.addEventListener('click', (ev) => {
  const opener = ev.target.closest('[data-confirm]');
  if (opener) {
    const form = opener.closest('form');
    if (!form.reportValidity()) return;
    const dialog = document.getElementById(opener.dataset.confirm);
    const amount = dialog.querySelector('[data-confirm-amount]');
    if (amount) amount.textContent = Number(form.elements.amount_jpy.value).toLocaleString('ja-JP');
    dialog.showModal();
    return;
  }
  const closer = ev.target.closest('[data-close]');
  if (closer) closer.closest('dialog').close();
});

// 金額欄でのEnterは、閉じたダイアログ内の「実行する」を既定のボタンとして送信してしまうので、確認ダイアログへ回す
document.addEventListener(
  'submit',
  (ev) => {
    const opener = ev.target.querySelector('[data-confirm]');
    if (!opener || ev.submitter?.closest('dialog[open]')) return;
    ev.preventDefault();
    ev.stopPropagation();
    opener.click();
  },
  true,
);

// 失敗の応答（RFC 9457のProblem JSON）のdetailを画面に出す。成功はHX-Refreshで読み直される。
document.addEventListener('htmx:responseError', (ev) => {
  const box = document.getElementById('action-error');
  if (!box) return;
  ev.target.querySelector('dialog[open]')?.close();
  let detail = '処理に失敗しました。';
  try {
    detail = JSON.parse(ev.detail.xhr.responseText).detail || detail;
  } catch {
    // Problem JSON以外の応答は既定の文言のまま出す
  }
  box.textContent = detail;
});
