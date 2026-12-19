import { defineConfig, devices } from "@playwright/test";

// kessai E2E設定
// - 起動: Goサーバは別に起動しておく（手順はREADME.md）。
// - 対象ブラウザ: Chromiumのみ。
// - baseURL: 既定はhttp://127.0.0.1:8080。ブラウザは127.0.0.1とlocalhostをhttpでも安全な接続とみなすので、Secure付きのCookieが届く。
export default defineConfig({
  testDir: ".",
  timeout: 60_000,
  reporter: [["list"]],
  use: {
    baseURL: process.env.KESSAI_BASE_URL || "http://127.0.0.1:8080",
    trace: "retain-on-failure",
    screenshot: "only-on-failure",
  },
  projects: [{ name: "chromium", use: { ...devices["Desktop Chrome"] } }],
});
