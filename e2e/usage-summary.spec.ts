import { expect, test } from "@playwright/test";
import { createHash } from "node:crypto";

test.beforeEach(async ({ page }) => {
  await page.clock.setFixedTime(new Date("2026-11-30T10:37:00Z"));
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
    "2026-11-30 13:00", "Mine-new", "2,300", "2,000", "300", "1,000", "100", "2"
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
  const hourly = "**/usage/hourly?hours=24&group_by=client_key&end=*";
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
  await page.route("**/usage/hourly?hours=24&group_by=client_key&end=*", (route) => route.fulfill({ json: [{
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
    const hour = page.locator("#usagePlot button").last();
    await hour.focus();
    await page.keyboard.press("Enter");
    release();
    await expect(page.locator("#usageRows tr").first()).toContainText("New caption");
    await expect(page.locator("#usageKeyFilter option:checked")).toHaveText("New caption");
    await expect(hour).toBeFocused();
    await expect(hour).toHaveAttribute("aria-pressed", "true");
  } finally { release(); }
});

test("the hourly chart and table follow the selected period and key", async ({ page }) => {
  const panel = page.locator("#usagePanel");
  const bars = panel.locator("#usagePlot button");
  const rows = panel.locator("#usageRows tr");
  const filter = panel.locator("#usageKeyFilter");
  const totals = panel.locator('[data-usage-total="total_tokens"]');
  await expect(bars).toHaveCount(24);
  await expect(bars.nth(21)).toHaveClass(/usage-bar-unknown/);
  await expect(bars.last()).toHaveAttribute("title", /2026-11-30 13:00.*2,300/);
  await bars.last().focus();
  await page.keyboard.press("ArrowLeft");
  await expect(bars.nth(22)).toBeFocused();
  await page.keyboard.press("Enter");
  await expect(bars.nth(22)).toHaveAttribute("aria-pressed", "true");
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText("2026-11-30 12:00");
  await expect(totals).toHaveText("3,500");
  await panel.locator("#usageClearHour").click();
  await expect(rows).toHaveCount(3);
  await expect(bars.nth(22)).toBeFocused();
  await bars.first().click();
  await expect(panel.locator("#usageHourEmpty")).toBeVisible();
  await panel.locator("#usageClearHour").click();
  const cachedColumn = rows.first().locator("td").nth(5);
  await expect(cachedColumn).toBeHidden();
  await panel.locator("#usageMetrics").click();
  await expect(cachedColumn).toBeVisible();
  await filter.selectOption("ab".repeat(32));
  await expect(bars.nth(22)).toHaveAttribute("title", /2026-11-30 12:00.*0/);
  await panel.locator("#usagePeriod").selectOption("12");
  await expect(bars).toHaveCount(12);
  await expect(filter).toHaveValue("ab".repeat(32));
  await expect(totals).toHaveText("2,300");
  await page.setViewportSize({ width: 390, height: 844 });
  await panel.locator("#usageMetrics").click();
  await panel.locator("#usagePeriod").scrollIntoViewIfNeeded();
  await expect(panel.locator("#usagePeriod")).toBeInViewport();
  await expect.poll(() => panel.locator("#usageTable").evaluate((table) => table.scrollWidth - table.clientWidth)).toBe(0);
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
});

test("the week and month presets load the full hourly range", async ({ page }) => {
  const panel = page.locator("#usagePanel");
  const period = panel.locator("#usagePeriod");
  const bars = panel.locator("#usagePlot button");
  await expect(bars).toHaveCount(24);
  await panel.locator("#usageKeyFilter").selectOption("ab".repeat(32));

  for (const [hours, firstHour] of [
    [168, "2026-11-23 14:00"],
    [720, "2026-10-31 14:00"],
  ] as const) {
    const request = page.waitForRequest((req) => {
      const { pathname, searchParams } = new URL(req.url());
      return pathname.endsWith("/usage/hourly") && searchParams.get("hours") === String(hours);
    });
    await period.selectOption(String(hours));
    expect(new URL((await request).url()).searchParams.get("end")).toBe("2026-11-30T11:00:00.000Z");
    await expect(bars).toHaveCount(hours);
    await expect(panel.locator("#usageChartFirst")).toHaveText(firstHour);
    await expect(panel.locator("#usageChartLast")).toHaveText("2026-11-30 13:00");
    await expect(panel.locator("#usageKeyFilter")).toHaveValue("ab".repeat(32));
  }
});

test("a key with no usage in a shorter period stays selected", async ({ page }) => {
  const panel = page.locator("#usagePanel");
  const filter = panel.locator("#usageKeyFilter");
  const selected = "ab".repeat(32);
  await filter.selectOption(selected);
  await page.route("**/usage/hourly?hours=12&group_by=client_key&end=*", (route) =>
    route.fulfill({ json: [{
      hour_utc: "2026-11-30T09:00:00Z", client_key_id: "mock-key-hash",
      total_tokens: 1200, input_tokens: 1000, output_tokens: 200, cached_tokens: 600,
      reasoning_tokens: 80, attempts: 1, attempts_without_usage: 0,
    }] }),
  );
  await panel.locator("#usagePeriod").selectOption("12");
  await expect(panel.locator("#usagePlot button")).toHaveCount(12);
  await expect(filter).toHaveValue(selected);
  await expect(panel.locator('[data-usage-total="total_tokens"]')).toHaveText("0");
  await expect(panel.locator("#usageHourEmpty")).toBeVisible();
  await filter.selectOption("");
  await expect(panel.locator("#usageRows tr")).toHaveCount(1);
  await expect(panel.locator('[data-usage-total="total_tokens"]')).toHaveText("1,200");
});

test("the period menu opens a server-time picker and refresh preserves the UTC request window", async ({ page }) => {
  const panel = page.locator("#usagePanel");
  const picker = page.locator("#usageRangePicker");
  const key = panel.locator("#usageKeyFilter");
  const period = panel.locator("#usagePeriod");
  const end = "2026-11-30T21:00:00.000Z";
  const requestedWindow = (url: string) => {
    const request = new URL(url);
    return request.pathname.endsWith("/usage/hourly") &&
      request.searchParams.get("hours") === "11" &&
      request.searchParams.get("end") === end;
  };
  await key.selectOption("ab".repeat(32));
  await period.selectOption("custom");
  await expect(picker).toBeVisible();
  await expect(picker.locator("#usageRangeNote")).toContainText("UTC+3");
  await expect(picker.locator("#usageRangeStartValue")).toHaveText("2026-11-29 14:00");
  await picker.locator('#usageCalendarDays button[tabindex="0"]').focus();
  await page.keyboard.press("ArrowRight");
  await page.keyboard.press("Enter");
  await picker.locator('#usageClock button[tabindex="0"]').focus();
  await page.keyboard.press("ArrowLeft");
  await page.keyboard.press("Enter");
  await expect(picker.locator("#usageRangeStartValue")).toHaveText("2026-11-30 13:00");
  await picker.locator("#usageRangeEnd").click();
  await picker.locator('#usageCalendarDays button[tabindex="0"]').focus();
  await page.keyboard.press("PageDown");
  await picker.locator(`#usageCalendarDays [data-day="${Date.parse("2026-12-01")}"]`).click();
  await picker.locator('#usageClock button[tabindex="0"]').focus();
  await page.keyboard.press("Home");
  await page.keyboard.press("Enter");
  await expect(picker.locator("#usageRangeEndValue")).toHaveText("2026-12-01 00:00");

  const applied = page.waitForRequest((request) => requestedWindow(request.url()));
  await picker.locator("#usageApplyRange").click();
  await applied;
  await expect(picker).toBeHidden();
  await expect(period).toBeFocused();
  await expect(period).toHaveValue("custom");
  await expect(panel.locator("#usageRangeSummary")).toHaveText("2026-11-30 13:00 → 2026-12-01 00:00");
  await expect(panel.locator("#usageChartFirst")).toHaveText("2026-11-30 13:00");
  await expect(panel.locator("#usageChartLast")).toHaveText("2026-11-30 23:00");
  await expect(panel.locator("#usagePlot button")).toHaveCount(11);
  await expect(key).toHaveValue("ab".repeat(32));
  const refreshed = page.waitForRequest((request) => requestedWindow(request.url()));
  await panel.locator("#usageRefresh").click();
  await refreshed;
  await expect(panel.locator("#usageRefresh")).toBeEnabled();
  await panel.locator("#usageRangeSummary").click();
  await expect(picker.locator("#usageRangeEndValue")).toHaveText("2026-12-01 00:00");
  await page.keyboard.press("Escape");
  await expect(panel.locator("#usageRangeSummary")).toBeFocused();
  await expect(period).toHaveValue("custom");
  await period.selectOption("12");
  await expect(panel.locator("#usagePlot button")).toHaveCount(12);
  await expect(panel.locator("#usageRangeSummary")).toBeHidden();
});

test("invalid draft dates can be canceled on a narrow screen without reloading usage", async ({ page }) => {
  const panel = page.locator("#usagePanel");
  const picker = page.locator("#usageRangePicker");
  await expect(panel.locator("#usagePlot button")).toHaveCount(24);
  let requests = 0;
  page.on("request", (request) => {
    if (new URL(request.url()).pathname.endsWith("/usage/hourly")) requests++;
  });
  await page.setViewportSize({ width: 390, height: 730 });
  const period = panel.locator("#usagePeriod");
  await period.selectOption("custom");
  await expect(picker).toBeVisible();
  await expect.poll(() => picker.evaluate((dialog) => dialog.scrollWidth - dialog.clientWidth)).toBe(0);
  await picker.locator('#usageCalendarDays button[tabindex="0"]').focus();
  await page.keyboard.press("Shift+PageUp");
  await page.keyboard.press("Enter");
  await expect(picker.locator("#usageApplyRange")).toBeDisabled();
  await expect(picker.locator("#usageRangeError")).toContainText("31");
  await page.keyboard.press("Escape");
  await expect(picker).toBeHidden();
  await expect(period).toBeFocused();
  await period.selectOption("custom");
  await expect(picker.locator("#usageRangeStartValue")).toHaveText("2026-11-29 14:00");
  await picker.locator("#usageRangeEnd").click();
  await picker.locator(`#usageCalendarDays [data-day="${Date.parse("2026-11-29")}"]`).click();
  await expect(picker.locator("#usageApplyRange")).toBeDisabled();
  await expect(picker.locator("#usageRangeError")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(panel.locator("#usagePeriod")).toHaveValue("24");
  expect(requests).toBe(0);
});
