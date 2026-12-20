import { test, expect, type Page } from "@playwright/test";
import { createHmac, randomUUID } from "node:crypto";

// 前提: seed.sql を適用済み。管理者の認証情報とWebhookの署名鍵は .env と同じ値を環境変数で渡す（README参照）。
const adminEmail = process.env.KESSAI_ADMIN_EMAIL ?? "";
const adminPassword = process.env.KESSAI_ADMIN_PASSWORD ?? "";
const webhookSecret = process.env.KESSAI_WEBHOOK_SECRET ?? "";
const capturedID = "01E2EPAYMENTCAPTURED000000";
const authorizedID = "01E2EPAYMENTAUTHORIZED0000";
// stripe-go の ConstructEvent は、イベントの api_version が stripe-go の対応バージョンと一致しないと拒否する
const stripeAPIVersion = process.env.KESSAI_STRIPE_API_VERSION ?? "2026-11-18.endive";

test.skip(!adminEmail || !adminPassword, "KESSAI_ADMIN_EMAIL と KESSAI_ADMIN_PASSWORD が未設定");

async function login(page: Page) {
  await page.goto("/admin/login");
  await page.getByLabel("メール").fill(adminEmail);
  await page.getByLabel("パスワード").fill(adminPassword);
  await page.getByRole("button", { name: "ログイン" }).click();
  await expect(page.getByRole("heading", { name: "決済一覧" })).toBeVisible();
}

test.describe.configure({ mode: "serial" });

test.describe("admin console", () => {
  // ログインはアカウントごとに15分で5回までなので、1回だけログインしてページを使い回す
  let page: Page;
  test.beforeAll(async ({ browser }) => {
    page = await (await browser.newContext()).newPage();
    await login(page);
  });
  test.afterAll(async () => {
    await page.context().close();
  });

  test("一覧を状態で絞り込み、詳細から確認ダイアログを経て返金できる", async () => {
    await page.goto("/admin/");
    await page.getByLabel("状態").selectOption("captured");
    await page.getByRole("button", { name: "絞り込む" }).click();
    await expect(page).toHaveURL(/state=captured/);
    // 一覧の写しをタブのsessionStorageに残さない
    expect(await page.evaluate(() => sessionStorage.getItem("htmx-history-cache"))).toBeNull();
    await expect(page.getByRole("link", { name: authorizedID })).toHaveCount(0);
    await page.getByRole("link", { name: capturedID }).click();

    await expect(page.getByRole("heading", { name: "決済詳細" })).toBeVisible();
    await page.getByLabel("返金額（円）").fill("300");
    await page.getByLabel("理由").fill("E2E");
    await page.getByRole("button", { name: "返金する" }).click();
    const dialog = page.locator("#refund-dialog");
    await expect(dialog).toContainText("300円を返金します");
    await dialog.getByRole("button", { name: "実行する" }).click();

    await expect(page.locator("dd", { hasText: "partially_refunded" })).toBeVisible();
    await expect(page.locator("dd", { hasText: "300円" })).toBeVisible();
    await expect(page.getByRole("cell", { name: "refund", exact: true })).toBeVisible();
  });

  test("サーバーが返金を拒んだら、ダイアログを閉じて理由を出す", async () => {
    await page.goto(`/admin/payments/${capturedID}`);
    // ブラウザの入力検証（max）を外し、残額を超える返金をサーバーに送る
    await page.getByLabel("返金額（円）").evaluate((el) => el.removeAttribute("max"));
    await page.getByLabel("返金額（円）").fill("5000");
    await page.getByRole("button", { name: "返金する" }).click();
    await page.locator("#refund-dialog").getByRole("button", { name: "実行する" }).click();

    await expect(page.locator("#refund-dialog")).not.toBeVisible();
    await expect(page.getByRole("alert")).toContainText("返金額が残額を超える");
    await expect(page.locator("dd", { hasText: "partially_refunded" })).toBeVisible();
  });

  test("金額欄でEnterを押しても、確認ダイアログを経ずに返金は送られない", async () => {
    await page.goto(`/admin/payments/${capturedID}`);
    let refundRequests = 0;
    page.on("request", (req) => {
      if (req.method() === "POST" && req.url().endsWith("/refund")) refundRequests++;
    });
    await page.getByLabel("返金額（円）").fill("100");
    await page.getByLabel("返金額（円）").press("Enter");

    const dialog = page.locator("#refund-dialog");
    await expect(dialog).toContainText("100円を返金します");
    await dialog.getByRole("button", { name: "やめる" }).click();
    await expect(dialog).not.toBeVisible();
    expect(refundRequests).toBe(0);
  });

  test("authorized の決済を確認ダイアログを経てキャプチャできる", async () => {
    await page.goto(`/admin/payments/${authorizedID}`);
    await page.getByRole("button", { name: "キャプチャする" }).click();
    const dialog = page.locator("#capture-dialog");
    await expect(dialog).toContainText("1,000円を全額キャプチャします");
    await dialog.getByRole("button", { name: "実行する" }).click();

    await expect(page.locator("dd", { hasText: "captured" })).toBeVisible();
    await expect(page.getByRole("button", { name: "キャプチャする" })).toHaveCount(0);
  });

  test("イベントログはWebhookの受信と処理をSSEで再読み込みなしに反映する", async () => {
    test.skip(!webhookSecret, "KESSAI_WEBHOOK_SECRET が未設定");
    await openEventLog(page);
    await expect(page.getByRole("heading", { name: "イベントログ" })).toBeVisible();

    // 1件目でパネルが差し替わった後も、2件目の通知で再び読み直せることまで確かめる
    for (let i = 0; i < 2; i++) {
      const eventID = await sendWebhook(page);
      const row = page.getByRole("row", { name: new RegExp(eventID) });
      await expect(row).toBeVisible();
      await expect(row).toContainText("処理済み", { timeout: 15_000 });
    }
  });

  test("再読み込みの最中に届いた通知も取りこぼさない", async () => {
    test.skip(!webhookSecret, "KESSAI_WEBHOOK_SECRET が未設定");
    await openEventLog(page);
    // 最初の再読み込みの応答（受信直後の内容）を3秒遅らせ、その間にOutboxの処理の通知を届かせる
    let delayed = false;
    await page.route("**/admin/events", async (route) => {
      if (delayed || route.request().headers()["hx-request"] !== "true") return route.continue();
      delayed = true;
      const response = await route.fetch();
      await new Promise((resolve) => setTimeout(resolve, 3000));
      await route.fulfill({ response });
    });
    const eventID = await sendWebhook(page);
    const row = page.getByRole("row", { name: new RegExp(eventID) });
    await expect(row).toContainText("処理済み", { timeout: 15_000 });
    await page.unroute("**/admin/events");
  });

  test("CSRFのCookieが切れた後の操作は、返金せずに画面を開き直すよう促す", async () => {
    await page.goto(`/admin/payments/${capturedID}`);
    await page.context().clearCookies({ name: "kessai_csrf" });
    await page.getByLabel("返金額（円）").fill("100");
    await page.getByRole("button", { name: "返金する" }).click();
    await page.locator("#refund-dialog").getByRole("button", { name: "実行する" }).click();
    await expect(page.getByRole("alert")).toContainText("画面を開き直してから操作し直してください");
    // サーバーの状態で返金されていないことを確かめる
    await page.reload();
    await expect(page.locator("dd", { hasText: "300円" })).toBeVisible();
  });

  // セッションを消すので最後に置く
  test("画面を開いた後に別の画面で返金されたら、送り直しても二重に返金しない", async () => {
    await page.goto(`/admin/payments/${capturedID}`);
    const other = await page.context().newPage();
    await other.goto(`/admin/payments/${capturedID}`);
    await other.getByLabel("返金額（円）").fill("100");
    await other.getByRole("button", { name: "返金する" }).click();
    await other.locator("#refund-dialog").getByRole("button", { name: "実行する" }).click();
    await expect(other.locator("dd", { hasText: "400円" })).toBeVisible();
    await other.close();

    await page.getByLabel("返金額（円）").fill("100");
    await page.getByRole("button", { name: "返金する" }).click();
    await page.locator("#refund-dialog").getByRole("button", { name: "実行する" }).click();
    await expect(page.getByRole("alert")).toContainText("画面を開き直して");
    await page.reload();
    await expect(page.locator("dd", { hasText: "400円" })).toBeVisible();
  });

  test("セッションが切れた後の操作は、ログイン画面へ移す", async () => {
    await page.goto(`/admin/payments/${capturedID}`);
    await page.context().clearCookies({ name: "kessai_admin_sid" });
    await page.getByLabel("返金額（円）").fill("100");
    await page.getByRole("button", { name: "返金する" }).click();
    await page.locator("#refund-dialog").getByRole("button", { name: "実行する" }).click();
    await expect(page).toHaveURL(/\/admin\/login$/);
  });

  test("ログアウトした後に戻るを押しても、決済の画面は出ない", async () => {
    await login(page);
    await page.goto(`/admin/payments/${capturedID}`);
    await page.getByRole("button", { name: "ログアウト" }).click();
    await expect(page.getByRole("heading", { name: "管理者ログイン" })).toBeVisible();
    await page.goBack();
    await expect(page.getByText(capturedID)).toHaveCount(0);
  });
});

// SSEのハブは接続済みの購読者にだけ通知するので、ストリームの応答（購読の登録後に返る）を待ってからWebhookを送る
async function openEventLog(page: Page) {
  const stream = page.waitForResponse((r) => r.url().endsWith("/admin/events/stream"));
  await page.goto("/admin/events");
  await stream;
}

async function sendWebhook(page: Page): Promise<string> {
  const eventID = `evt_e2e_${randomUUID().replaceAll("-", "")}`;
  const payload = JSON.stringify({
    id: eventID,
    object: "event",
    api_version: stripeAPIVersion,
    created: Math.floor(Date.now() / 1000),
    type: "payment_intent.succeeded",
    data: { object: { id: "pi_e2e_unknown", object: "payment_intent", amount: 1000 } },
  });
  const timestamp = Math.floor(Date.now() / 1000);
  const signature = createHmac("sha256", webhookSecret).update(`${timestamp}.${payload}`).digest("hex");
  const resp = await page.request.post("/webhooks/stripe", {
    data: payload,
    headers: { "Content-Type": "application/json", "Stripe-Signature": `t=${timestamp},v1=${signature}` },
  });
  expect(resp.status()).toBe(200);
  return eventID;
}
