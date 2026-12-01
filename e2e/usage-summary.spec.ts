import { expect, test } from "@playwright/test";
import { createHash } from "node:crypto";

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem("cli-proxy-auth", JSON.stringify({ state: {
      apiBase: "http://127.0.0.1:4173", managementKey: "mock-management-key"
    } }));
  });
  await page.goto("/#/sessions");
});

test("API key summary is visible and filtering updates rows and totals", async ({ page }) => {
  const panel = page.locator("#usagePanel");
  const rows = panel.locator("#usageRows tr");
  await expect(rows).toHaveCount(3);
  await expect(rows.first()).toBeVisible();
  await expect(panel.locator("th")).toHaveCount(8);
  await expect(rows.first().locator("td")).toHaveText([
    "2026-11-30 10:00", "Mine-new", "2,300", "2,000", "300", "1,000", "100", "2"
  ]);
  await expect(rows.first().locator("td").nth(1)).toHaveAttribute("title", "billing · " + "ab".repeat(32));
  await expect(rows.nth(1).locator("td").nth(1)).toContainText("Key");
  await expect(rows.nth(2).locator("td").nth(1)).toHaveText("cd".repeat(32));
  await expect(panel.locator('[data-usage-total="total_tokens"]')).toHaveText("3,500");
  await panel.locator("#usageKeyFilter").selectOption("ab".repeat(32));
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText("Mine-new");
  await expect(panel.locator("#usageKeyFilter option:checked")).toHaveText("Mine-new");
  await expect(panel.locator('[data-usage-total="total_tokens"]')).toHaveText("2,300");
  await panel.locator("#usageRefresh").click();
  await expect(panel.locator("#usageKeyFilter")).toHaveValue("ab".repeat(32));
  await expect(rows).toHaveCount(1);
  await panel.locator("#usageKeyFilter").selectOption("");
  await expect(rows).toHaveCount(3);
  await expect(panel.locator('[data-usage-total="cached_tokens"]')).toHaveText("1,600");
});

test("failed and empty reports leave sessions usable and recover on refresh", async ({ page }) => {
  const panel = page.locator("#usagePanel");
  await expect(panel.locator("#usageRows tr")).toHaveCount(3);
  const hourly = "**/usage/hourly?hours=24&group_by=client_key";
  await page.route(hourly, (route) => route.fulfill({ status: 503 }));
  await panel.locator("#usageRefresh").click();
  await expect(panel.locator("#usageError")).toBeVisible();
  await expect(panel.locator("#usageKeyFilter")).toBeDisabled();
  await expect(panel.locator("table")).toBeHidden();
  await expect(page.locator("#rows tr")).toHaveCount(1);
  await page.unroute(hourly);
  await page.route(hourly, (route) => route.fulfill({ json: [] }));
  await panel.locator("#usageRefresh").click();
  await expect(panel.locator("#usageEmpty")).toBeVisible();
  await page.unroute(hourly);
  await panel.locator("#usageRefresh").click();
  await expect(panel.locator("#usageRows tr")).toHaveCount(3);
  await expect(panel.locator("#usageKeyFilter")).toBeEnabled();
});

test("the full configured API key is shown in usage rows and filters without persistence", async ({ page }) => {
  const key = "sk-e2e-full-<api>-key";
  const id = createHash("sha256").update(key).digest("hex");
  await page.route("**/v8/management/config/access/api-keys", (route) => route.fulfill({ json: [key] }));
  await page.route("**/cpa-session-archive/sessions?**", (route) => route.fulfill({ json: [{
    session_id: "full-key-session", key_id: id, requests: 1,
    last_at: "2026-11-30T10:00:00Z"
  }] }));
  await page.route("**/usage/hourly?hours=24&group_by=client_key", (route) => route.fulfill({ json: [{
    hour_utc: "2026-11-30T10:00:00Z", client_key_id: id, client_key_alias: "Fixture",
    total_tokens: 1200, input_tokens: 1000, output_tokens: 200, cached_tokens: 600,
    reasoning_tokens: 80, attempts_without_usage: 0
  }] }));
  await page.reload();
  await expect(page.locator("#usageRows tr")).toHaveCount(1);
  await expect(page.locator("#usageRows td").nth(1)).toHaveText("Fixture · " + key);
  await expect(page.locator("#rows .key-pill")).toHaveText(key);
  await expect(page.locator("#rows .key-pill")).toHaveCSS("white-space", "normal");
  await page.locator("#usageKeyFilter").selectOption(id);
  await expect(page.locator("#usageKeyFilter option:checked")).toHaveText("Fixture · " + key);
  expect(await page.evaluate(() => JSON.stringify(localStorage))).not.toContain(key);
  expect(await page.evaluate(() => JSON.stringify(sessionStorage))).not.toContain(key);
});

test("archive aliases remain available when Key Access metadata is unavailable", async ({ page }) => {
  await page.route("**/plugins/cpa-key-auth-policy/state", (route) => route.fulfill({ status: 404 }));
  await page.reload();
  await expect(page.locator("#usageRows tr").first()).toContainText("Billing bot");
  await page.locator("#usageKeyFilter").selectOption("ab".repeat(32));
  await expect(page.locator("#usageKeyFilter option:checked")).toHaveText("Billing bot");
});

test("a delayed caption updates labels without delaying usage", async ({ page }) => {
  let release!: () => void;
  const pending = new Promise<void>((resolve) => { release = resolve; });
  await page.route("**/plugins/cpa-key-auth-policy/state", async (route) => {
    await pending;
    await route.fulfill({ json: { policy: { keys: [
      { client_key_id: "ab".repeat(32), label: "New caption" }
    ] } } });
  });
  try {
    await page.reload();
    await expect(page.locator("#usageRows tr").first()).toContainText("Billing bot");
    await page.locator("#usageKeyFilter").selectOption("ab".repeat(32));
    release();
    await expect(page.locator("#usageRows tr").first()).toContainText("New caption");
    await expect(page.locator("#usageKeyFilter option:checked")).toHaveText("New caption");
  } finally { release(); }
});
