import { expect, test } from "@playwright/test";

const resource = "/v0/resource/plugins/cpa-session-archive/index.html";
const archiveAPI = "/v0/management/plugins/cpa-session-archive";
const panelPath = "/mock-panel.html";

function archivePanelFixture() {
  return {
    contentType: "text/html",
    body: `<!doctype html><html lang="en"><body style="margin:0">
        <iframe id="archive" style="border:0;width:100%;height:100vh"></iframe>
        <script>
          const frame = document.getElementById("archive");
          addEventListener("message", async (event) => {
            if (event.source !== frame.contentWindow ||
                event.data.type !== "cpa-session-archive:management-get:v1") return;
            const response = await fetch(event.data.path);
            const data = response.ok ? await response.json() : undefined;
            event.ports[0].postMessage({ status: response.status, data });
            event.ports[0].close();
          });
          frame.src = "${resource}?cpa-panel-connection=1";
        </script></body></html>`,
  };
}

test("the embedded archive opens sessions and exports through the panel without a key", async ({
  page,
}) => {
  await page.route("**" + panelPath, (route) =>
    route.fulfill(archivePanelFixture()),
  );
  const frameRequests: string[] = [];
  const panelRequests: string[] = [];
  page.on("request", (request) => {
    if (!new URL(request.url()).pathname.startsWith(archiveAPI)) return;
    const requests = request.frame() === page.mainFrame() ? panelRequests : frameRequests;
    requests.push(new URL(request.url()).pathname);
  });

  await page.goto(panelPath);
  const archive = page.frameLocator("#archive");
  const firstSession = archive.locator("#rows tr").first();
  await expect(firstSession).toContainText("mock-long-project");
  await expect(archive.locator("#login")).toBeHidden();
  await firstSession.click();
  await expect(archive.locator(".turn-card").first()).toBeVisible();
  const download = page.waitForEvent("download");
  await archive.locator("#download").click();
  expect((await download).suggestedFilename()).toBe(
    "mock-session-long-content.archive.jsonl",
  );
  expect(frameRequests).toEqual([]);
  expect(panelRequests).toContain(archiveAPI + "/sessions");
  expect(panelRequests).toContain(archiveAPI + "/export");
  expect(await page.evaluate(() => localStorage.getItem("cli-proxy-auth"))).toBeNull();
});

test("a panel request failure appears without offering a second login", async ({ page }) => {
  await page.route("**" + panelPath, (route) =>
    route.fulfill({
      contentType: "text/html",
      body: `<!doctype html><html lang="en"><body>
        <iframe id="archive"></iframe>
        <script>
          addEventListener("message", (event) => {
            event.ports[0].postMessage({ status: 503 });
            event.ports[0].close();
          });
          document.getElementById("archive").src = "${resource}?cpa-panel-connection=1";
        </script></body></html>`,
    }),
  );
  await page.goto(panelPath);
  const archive = page.frameLocator("#archive");
  await expect(archive.locator("#panelConnectionError")).toContainText("503");
  await expect(archive.locator("#login")).toBeHidden();
});

test("the first session rows appear while statistics, filters and key metadata are pending", async ({
  page,
}, testInfo) => {
  let release!: () => void;
  const pending = new Promise<void>((resolve) => { release = resolve; });
  let sessionQueries = 0;
  await page.route("**" + archiveAPI + "/sessions?**", (route) => {
    sessionQueries++;
    return route.continue();
  });
  await page.route(/\/(stats|facets|api-key-aliases)$/, async (route) => {
    await pending;
    await route.continue();
  });
  await page.route("**" + panelPath, (route) => route.fulfill(archivePanelFixture()));
  try {
    await page.goto(panelPath);
    const archive = page.frameLocator("#archive");
    const firstSession = archive.locator("#rows tr").first();
    await expect(firstSession).toContainText("mock-long-project");
    await expect(archive.locator("#cards .card")).toHaveCount(0);
    if (process.env.ARCHIVE_STARTUP_SCREENSHOT) {
      await firstSession.scrollIntoViewIfNeeded();
      await page.locator("#archive").screenshot({ path: testInfo.outputPath("sessions-before-statistics.png") });
    }
    release();
    await expect(archive.locator("#cards .card")).toHaveCount(3);
    await expect(archive.locator("#filters [data-facet]").first()).toBeVisible();
    await expect(firstSession.locator(".key-pill")).toHaveText("长文本测试 Key");
    expect(sessionQueries).toBe(1);
  } finally {
    release();
  }
});

test("hourly usage remains available when the session query stalls and fails", async ({ page }) => {
  let releaseSessions!: () => void;
  const pendingSessions = new Promise<void>((resolve) => { releaseSessions = resolve; });
  await page.route("**" + archiveAPI + "/sessions?**", async (route) => {
    await pendingSessions;
    await route.fulfill({ status: 502 });
  });
  await page.route("**" + panelPath, (route) => route.fulfill({
    contentType: "text/html",
    body: `<!doctype html><html lang="en"><body>
      <iframe id="archive"></iframe>
      <script>
        addEventListener("message", async (event) => {
          const response = await fetch(event.data.path, {
            headers: { Authorization: "Bearer mock-management-key" }
          });
          const data = response.ok ? await response.json() : undefined;
          event.ports[0].postMessage({ status: response.status, data });
          event.ports[0].close();
        });
        document.getElementById("archive").src = "${resource}?cpa-panel-connection=1";
      </script></body></html>`,
  }));
  try {
    await page.goto(panelPath);
    const archive = page.frameLocator("#archive");
    await archive.locator("#usageLink").click();
    await expect(archive.locator("#usagePanel")).toBeVisible();
    await expect(archive.locator("#usageRows tr")).toHaveCount(3);
    releaseSessions();
    await expect(archive.locator("#panelConnectionError")).toContainText("502");
    await expect(archive.locator("#usageRows tr")).toHaveCount(3);
    await archive.locator("#usageKeyFilter").selectOption("ab".repeat(32));
    await expect(archive.locator("#usageRows tr")).toHaveCount(1);
    await expect(archive.locator("#usageRows")).toContainText("Mine-new");
    await expect(archive.locator("#login")).toBeHidden();
  } finally {
    releaseSessions();
  }
});

test("the standalone archive loads hourly usage while its session query stalls", async ({ page }) => {
  let release!: () => void;
  const pending = new Promise<void>((resolve) => { release = resolve; });
  await page.route("**" + archiveAPI + "/sessions?**", async (route) => {
    await pending;
    await route.fulfill({ status: 502 });
  });
  await page.addInitScript(() => {
    localStorage.setItem("cli-proxy-auth", JSON.stringify({ state: {
      apiBase: location.origin, managementKey: "mock-management-key",
    } }));
  });
  try {
    await page.goto(resource);
    await expect(page.locator("#usageRows tr")).toHaveCount(3);
    await expect(page.locator("#login")).toBeHidden();
    release();
    await expect(page.locator("#loginError")).toContainText("502");
    await expect(page.locator("#usageRows tr")).toHaveCount(3);
  } finally {
    release();
  }
});

test("opening the archive directly still accepts a management key", async ({ page }) => {
  await page.route("**" + archiveAPI + "/stats", async (route) => {
    if (route.request().headers().authorization === "Bearer mock-management-key") {
      await route.continue();
    } else {
      await route.fulfill({ status: 401 });
    }
  });
  await page.goto(resource + "?cpa-panel-connection=1");
  await expect(page.locator("#login")).toBeVisible();
  await page.locator("#key").fill("mock-management-key");
  await page.locator("#login button").click();
  await expect(page.locator("#rows tr").first()).toContainText("mock-long-project");
  await expect(page.locator("#login")).toBeHidden();
});

for (const format of ["v1", "v2", "remembered"] as const) {
  test(`opening the archive reuses the panel's ${format}-obfuscated login`, async ({ page }) => {
    await page.addInitScript((format) => {
      const json = JSON.stringify({
        state: { apiBase: location.origin, managementKey: "mock-management-key", rememberPassword: true },
      });
      // Same obfuscation as the CPA management panel: v2 is keyed by the host, v1 also by the UA.
      const salt = new TextEncoder().encode(
        "cli-proxy-api-webui::secure-storage|" +
          location.host +
          (format === "v1" ? "|" + navigator.userAgent : ""),
      );
      let bin = "";
      new TextEncoder().encode(json).forEach((byte, i) => {
        bin += String.fromCharCode(byte ^ salt[i % salt.length]);
      });
      const current = format === "remembered";
      if (current) localStorage.setItem("cli-proxy-auth", '{"state":{"rememberPassword":false}}');
      localStorage.setItem(
        current ? "cli-proxy-auth:remembered" : "cli-proxy-auth",
        "enc::" + (current ? "v2" : format) + "::" + btoa(bin),
      );
    }, format);
    await page.route("**" + archiveAPI + "/stats", async (route) => {
      if (route.request().headers().authorization === "Bearer mock-management-key") {
        await route.continue();
      } else {
        await route.fulfill({ status: 401 });
      }
    });
    await page.goto(resource);
    await expect(page.locator("#rows tr").first()).toContainText("mock-long-project");
    await expect(page.locator("#login")).toBeHidden();
  });
}
