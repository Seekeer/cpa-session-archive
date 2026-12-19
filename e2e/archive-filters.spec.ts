import { expect, test } from "@playwright/test";

const api = "**/v0/management/plugins/cpa-session-archive/sessions?*";
const key = "ab".repeat(32);

test.beforeEach(async ({ page }) => {
  await page.clock.setFixedTime(new Date("2026-11-30T10:37:00Z"));
  await page.addInitScript(() => localStorage.setItem("cli-proxy-auth", JSON.stringify({
    state: { apiBase: "http://127.0.0.1:4173", managementKey: "mock-management-key" }
  })));
  await page.goto("/#/sessions");
  await expect(page.locator("#rows tr")).toHaveCount(1);
});

test("archive and usage are separate pages and archive selectors query sessions", async ({ page }, testInfo) => {
  await expect(page.locator("#usagePanel")).toBeHidden();
  await expect(page.locator(".sidebar")).toBeVisible();
  await page.locator("#usageLink").click();
  await expect(page.locator("#usagePanel")).toBeVisible();
  await expect(page.locator(".sessions-panel")).toBeHidden();
  await expect(page.locator(".sidebar")).toBeHidden();
  await expect(page.locator("#cards")).toBeHidden();
  await page.locator("#archiveLink").click();
  const periodRequest = page.waitForRequest((req) => req.url().includes("/sessions?") && req.url().includes("started_after="));
  await page.locator("#archivePeriod").selectOption("24");
  const period = new URL((await periodRequest).url());
  expect(period.searchParams.get("started_after")).toBe("2026-11-29T10:37:00.000Z");
  expect(period.searchParams.get("started_before")).toBe("2026-11-30T10:37:00.000Z");
  const keyRequest = page.waitForRequest((req) => req.url().includes("client_key=" + key));
  await page.locator("#archiveKeyFilter").selectOption(key);
  const filtered = new URL((await keyRequest).url());
  expect(filtered.searchParams.get("client_key")).toBe(key);
  expect(filtered.searchParams.has("started_after")).toBe(true);
  const matchingRequest = page.waitForRequest(req => req.url().includes("metadata_only=true"));
  await page.locator("#rows tr").first().click();
  const matching = new URL((await matchingRequest).url());
  expect(matching.searchParams.get("client_key")).toBe(key);
  expect(matching.searchParams.has("started_after")).toBe(true);
  await expect(page.locator("#detail .request-list-item")).toHaveCount(1);
  await page.locator("#detail .request-list-item").click();
  await expect(page.locator("#requestView")).toHaveClass(/open/);
  await page.locator("#requestView .back-button").click();
  await expect(page.locator("#drawer")).toHaveClass(/open/);
  await page.locator("#drawer .back-button").click();
  await expect(page.locator("#archiveKeyFilter")).toHaveValue(key);
  await expect(page.locator("#archivePeriod")).toHaveValue("24");
  await page.evaluate(() => { document.documentElement.lang = "ru"; });
  await expect(page.locator("#archivePeriod option:checked")).toHaveText("\u041f\u043e\u0441\u043b\u0435\u0434\u043d\u0438\u0435 24 \u0447\u0430\u0441\u0430");
  await page.screenshot({ path: testInfo.outputPath("archive-filtered.png"), fullPage: true });
  await page.locator("#usageLink").click();
  await expect(page.locator("#usagePanel")).toBeVisible();
  await page.screenshot({ path: testInfo.outputPath("token-usage.png"), fullPage: true });
});

test("empty and failed filtered lists clear previous results and can recover", async ({ page }) => {
  await page.route(api, route => route.fulfill({ json: [] }));
  await page.locator("#archivePeriod").selectOption("24");
  await expect(page.locator("#rows .empty")).toBeVisible();
  await page.unroute(api);
  await page.route(api, route => route.fulfill({ status: 503 }));
  await page.locator("#archivePeriod").selectOption("48");
  await expect(page.locator("#archiveError")).toBeVisible();
  await expect(page.locator("#rows tr")).toHaveCount(0);
  await page.unroute(api);
  await page.locator("#archivePeriod").selectOption("");
  await expect(page.locator("#rows tr")).toHaveCount(1);
  await expect(page.locator("#archiveError")).toBeHidden();
});

test("a slower previous filter response cannot replace the selected key", async ({ page }) => {
  let release!: () => void;
  const delayed = new Promise<void>(resolve => { release = resolve; });
  await page.route(api, async route => {
    if (!new URL(route.request().url()).searchParams.has("client_key")) {
      await delayed;
      await route.fulfill({ json: [{ session_id: "stale", summary: "Stale result" }] });
    } else await route.fulfill({ json: [] });
  });
  const pending = page.waitForRequest(req => req.url().includes("started_after="));
  await page.locator("#archivePeriod").selectOption("24");
  await pending;
  await page.locator("#archiveKeyFilter").selectOption(key);
  await expect(page.locator("#rows .empty")).toBeVisible();
  release();
  await expect(page.locator("#rows")).not.toContainText("Stale result");
});

test("usage resource opens its own page directly", async ({ page }) => {
  await page.goto("/v0/resource/plugins/cpa-session-archive/usage.html");
  await expect(page.locator("#usagePanel")).toBeVisible();
  await expect(page.locator(".sessions-panel")).toBeHidden();
});
