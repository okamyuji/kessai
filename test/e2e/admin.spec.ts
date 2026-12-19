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
    page = await browser.newPage();
    await login(page);
  });
  test.afterAll(async () => {
    await page.close();
  });

  test("一覧を状態で絞り込み、詳細から確認ダイアログを経て返金できる", async () => {
    await page.goto("/admin/");
    await page.getByLabel("状態").selectOption("captured");
    await page.getByRole("button", { name: "絞り込む" }).click();
    await expect(page).toHaveURL(/state=captured/);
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
    await expect(page.getByRole("alert")).not.toBeEmpty();
    await expect(page.locator("dd", { hasText: "partially_refunded" })).toBeVisible();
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
    await page.goto("/admin/events");
    await expect(page.getByRole("heading", { name: "イベントログ" })).toBeVisible();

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

    // 再読み込みせずに、受信の行が現れ、Outboxの処理後に「処理済み」へ変わる
    const row = page.getByRole("row", { name: new RegExp(eventID) });
    await expect(row).toBeVisible();
    await expect(row).toContainText("処理済み", { timeout: 15_000 });
  });
});
