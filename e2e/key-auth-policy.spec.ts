import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { expect, test, type Page } from "@playwright/test";

const resource = "/v0/resource/plugins/cpa-key-auth-policy/index.html";
const api = "/v0/management/plugins/cpa-key-auth-policy";
const managementKey = "mock-management-key";
const pageHTML = readFileSync(new URL("../internal/keyauth/web/index.html", import.meta.url));
const sha = (value: string) => createHash("sha256").update(value).digest("hex");
const billing = sha("sk-e2e-billing");
const team = sha("sk-e2e-team");

type Rule = { client_key_id: string; label: string; mode: string; auths: string[] };
type Policy = { version: number; revision: number; updated_at: string; default: string; keys: Rule[] };

function stateFor(policy: Policy) {
  return {
    plugin: "cpa-key-auth-policy",
    version: "0.1.0",
    state_path: "/data/cpa-key-auth-policy.json",
    policy,
    auths: [
      { id: "claude-1.json", auth_index: "3333333333333333", name: "claude-1.json", provider: "claude", label: "Claude team", status: "disabled", disabled: true },
      { id: "codex-1.json", auth_index: "1111111111111111", name: "codex-1.json", provider: "codex", email: "one@example.com", status: "active" },
      { id: "codex-2.json", auth_index: "2222222222222222", name: "codex-2.json", provider: "codex", email: "two@example.com", status: "active", unavailable: true, next_retry_after: "2026-11-30T15:00:00Z" },
    ],
    seen_keys: [{ client_key_id: team, last_seen: new Date().toISOString() }],
  };
}

type StoredLogin = "plain" | "v1" | "v2" | "remembered" | "none";

async function openPage(page: Page, conflict = false, login: StoredLogin = "plain", embedded = false) {
  let policy: Policy = {
    version: 1,
    revision: 3,
    updated_at: "2026-11-30T14:02:00Z",
    default: "allow",
    keys: [{ client_key_id: billing, label: "Billing bot", mode: "only", auths: ["codex-1.json"] }],
  };
  const puts: Array<Record<string, unknown>> = [];
  const sentBodies: string[] = [];
  page.on("request", (request) => {
    const body = request.postData();
    if (body) sentBodies.push(body);
  });
  await page.addInitScript(({ key, format }) => {
    if (format === "none") return;
    const json = JSON.stringify({
      state: { apiBase: location.origin, managementKey: key, rememberPassword: true },
    });
    if (format === "plain") return localStorage.setItem("cli-proxy-auth", json);
    // Same obfuscation as the CPA management panel: v2 is keyed by the host, v1 also by the UA.
    const salt = new TextEncoder().encode(
      "cli-proxy-api-webui::secure-storage|" + location.host + (format === "v1" ? "|" + navigator.userAgent : ""),
    );
    let bin = "";
    new TextEncoder().encode(json).forEach((byte, i) => { bin += String.fromCharCode(byte ^ salt[i % salt.length]); });
    const current = format === "remembered";
    if (current) localStorage.setItem("cli-proxy-auth", '{"state":{"rememberPassword":false}}');
    localStorage.setItem(
      current ? "cli-proxy-auth:remembered" : "cli-proxy-auth",
      "enc::" + (current ? "v2" : format) + "::" + btoa(bin),
    );
  }, { key: managementKey, format: login });
  await page.route("**" + resource + "*", (route) => route.fulfill({ contentType: "text/html; charset=utf-8", body: pageHTML }));
  await page.route("**/v8/management/config/access/api-keys", (route) => route.fulfill({ json: ["sk-e2e-billing", "sk-e2e-team"] }));
  await page.route("**/v0/management/api-key-aliases", (route) =>
    route.fulfill({ json: { items: [{ apiKeyHash: team, alias: "Team CLI" }] } }),
  );
  await page.route("**/v0/management/plugins/cpa-session-archive/identity-mappings", (route) =>
    route.fulfill({ status: 404, json: { error: "not found" } }),
  );
  await page.route("**" + api + "/state", (route) => {
    if (route.request().headers()["authorization"] !== "Bearer " + managementKey) return route.fulfill({ status: 401, json: { error: "unauthorized" } });
    return route.fulfill({ json: stateFor(policy) });
  });
  await page.route("**" + api + "/policy", (route) => {
    const body = route.request().postDataJSON() as Policy;
    puts.push(body as unknown as Record<string, unknown>);
    if (conflict || body.revision !== policy.revision)
      return route.fulfill({ status: 409, json: { error: "conflict", revision: policy.revision } });
    policy = { ...body, version: 1, revision: policy.revision + 1, updated_at: new Date().toISOString() };
    return route.fulfill({ json: stateFor(policy) });
  });
  if (embedded) {
    await page.route("**/mock-key-policy-panel.html", (route) => route.fulfill({
      contentType: "text/html",
      body: `<!doctype html><html lang="en"><body><iframe id="keyAuth"></iframe><script>
        const frame = document.getElementById('keyAuth');
        addEventListener('message', async event => {
          if (event.source !== frame.contentWindow || event.data.type !== 'cpa-key-auth-policy:management-request:v1') return;
          const response = await fetch(event.data.path, {
            method: event.data.method,
            headers: {Authorization:'Bearer mock-management-key','Content-Type':'application/json'},
            body: event.data.body === undefined ? undefined : JSON.stringify(event.data.body)
          });
          const data = await response.json();
          event.ports[0].postMessage({status:response.status,data}); event.ports[0].close();
        });
        frame.src='${resource}?cpa-panel-connection=1';
      </script></body></html>`,
    }));
    await page.goto('/mock-key-policy-panel.html');
  } else {
    await page.goto(resource);
  }
  const target = embedded ? page.frameLocator('#keyAuth') : page;
  await expect(target.locator(".key").first()).toBeVisible();
  return { puts, sentBodies, target };
}

test("embedded key access reads and saves with the panel session and shows full API keys", async ({ page }) => {
  const { puts, target } = await openPage(page, false, "none", true);
  await expect(target.locator("#login")).toBeHidden();
  await expect(target.locator(`.key[data-id="${billing}"]`)).toContainText("sk-e2e-billing");
  await target.locator(`.key[data-id="${billing}"]`).click();
  await expect(target.locator("#detail")).toContainText("sk-e2e-billing");
  await target.locator("#labelInput").fill("Updated billing");
  await target.locator("#labelInput").dispatchEvent("change");
  await target.locator("#btnSave").click();
  await expect.poll(() => puts.length).toBe(1);
  expect(JSON.stringify(puts)).not.toContain("sk-e2e-billing");
  await expect(target.locator("#login")).toBeHidden();
  expect(await page.evaluate(() => localStorage.getItem('cli-proxy-auth'))).toBeNull();
});

test("a key is limited to the selected auth files and only digests are saved", async ({ page }) => {
  const { puts } = await openPage(page);
  const billingRow = page.locator(`.key[data-id="${billing}"]`);
  await expect(billingRow).toContainText("Billing bot");
  await expect(billingRow).toContainText("1 of 3");
  await expect(page.locator(`.key[data-id="${team}"]`)).toContainText("Team CLI");
  await expect(page.locator(`.key[data-id="${team}"]`)).toContainText("default · all");

  await billingRow.click();
  const detail = page.locator("#detail");
  await expect(detail.locator('input[name="mode"][value="only"]')).toBeChecked();
  await expect(detail.locator('input[data-auth="codex-1.json"]')).toBeChecked();
  await expect(detail.locator('input[data-auth="codex-2.json"]')).not.toBeChecked();
  await expect(detail.locator(".warn")).toContainText("Only one allowed auth file works right now");
  await expect(detail.getByText("one@example.com")).toBeVisible();

  await detail.locator('input[data-auth="codex-2.json"]').check();
  await expect(page.locator("#dirtyText")).toHaveText("Unsaved changes: 1");
  await expect(billingRow).toContainText("2 of 3");
  await page.locator("#btnSave").click();
  await expect(page.locator("#dirtyText")).toHaveText("Saved");
  expect(puts).toHaveLength(1);
  expect(puts[0]).toEqual({
    default: "allow",
    keys: [{ client_key_id: billing, label: "Billing bot", mode: "only", auths: ["codex-1.json", "codex-2.json"] }],
    version: 1,
    revision: 3,
  });
});

for (const login of ["v1", "v2", "remembered"] as const) {
  test(`the panel's ${login}-obfuscated login is reused without asking for a key`, async ({ page }) => {
    await openPage(page, false, login);
    await expect(page.locator(`.key[data-id="${billing}"]`)).toContainText("Billing bot");
    await expect(page.locator("#login")).toBeHidden();
  });
}

test("a pasted key is hashed in the browser and never sent", async ({ page }) => {
  const { puts, sentBodies } = await openPage(page);
  const raw = "sk-e2e-new-application-key";
  await page.locator("#btnAdd").click();
  await page.locator("#addValue").fill(raw);
  await expect(page.locator("#addHash")).toHaveText("client_key_id " + sha(raw));
  await page.locator("#addLabel").fill("New app");
  await page.locator("#addOk").click();
  await expect(page.locator("#addValue")).toHaveValue("");

  const detail = page.locator("#detail");
  await expect(detail).toContainText(sha(raw));
  await detail.locator('input[name="mode"][value="only"]').check();
  await expect(detail.locator(".warn.red")).toContainText("may use no auth file");
  await detail.locator('input[data-auth="claude-1.json"]').check();
  await page.locator("#btnSave").click();
  await expect(page.locator("#dirtyText")).toHaveText("Saved");

  const saved = (puts[0].keys as Rule[]).find((rule) => rule.client_key_id === sha(raw));
  expect(saved).toEqual({ client_key_id: sha(raw), label: "New app", mode: "only", auths: ["claude-1.json"] });
  for (const body of sentBodies) expect(body).not.toContain(raw);
});

test("switching the default to deny asks first", async ({ page }) => {
  await openPage(page);
  await page.locator("#defaultMode").selectOption("deny");
  await expect(page.locator("#confirmModal")).toBeVisible();
  await page.locator("#confirmNo").click();
  await expect(page.locator("#defaultMode")).toHaveValue("allow");
  await expect(page.locator("#dirtyText")).toHaveText("No changes");

  await page.locator("#defaultMode").selectOption("deny");
  await page.locator("#confirmYes").click();
  await expect(page.locator("#defaultHint")).toHaveText("Keys without a rule get no auth file at all.");
  await expect(page.locator(`.key[data-id="${team}"]`)).toContainText("default · denied");
  await page.locator(`.key[data-id="${team}"]`).click();
  await expect(page.locator("#detail .warn.red")).toContainText("The default denies this key");
});

test("a stale revision keeps the draft and explains the conflict", async ({ page }) => {
  await openPage(page, true);
  await page.locator(`.key[data-id="${billing}"]`).click();
  await page.locator('#detail input[name="mode"][value="all"]').check();
  await page.locator("#btnSave").click();
  await expect(page.locator("#dirtyText")).toContainText("The rules changed in another window");
  await expect(page.locator(`.key[data-id="${billing}"]`)).toContainText("not saved");
});
