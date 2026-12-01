import { expect, test } from "@playwright/test";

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
    "2026-11-30 10:00", "Billing bot", "2,300", "2,000", "300", "1,000", "100", "2"
  ]);
  await expect(rows.first().locator("td").nth(1)).toHaveAttribute("title", "billing · " + "ab".repeat(32));
  await expect(rows.nth(1).locator("td").nth(1)).toContainText("Key");
  await expect(rows.nth(2).locator("td").nth(1)).toHaveText("cdcdcdcdcdcd…");
  await expect(panel.locator('[data-usage-total="total_tokens"]')).toHaveText("3,500");
  await panel.locator("#usageKeyFilter").selectOption("ab".repeat(32));
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText("Billing bot");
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
