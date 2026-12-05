import { expect, test, type Page } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

// The mock backend logs each connection check it answers, so a test can see which rows the
// page checked by itself and which ones waited for a click.
type CheckCall = { method: string; id: string; automatic: boolean };

function recordChecks(page: Page): CheckCall[] {
  const calls: CheckCall[] = [];
  page.on("console", (msg) => {
    const m = /connection check (\w+) (\w+) automatic=(true|false)/.exec(msg.text());
    if (m) {
      calls.push({ method: m[1] ?? "", id: m[2] ?? "", automatic: m[3] === "true" });
    }
  });
  return calls;
}

function modelRow(page: Page, label: string) {
  return page.locator("#settings-assistant .row").filter({ hasText: label });
}

function networkRow(page: Page, label: string) {
  return page.locator("#settings-network .row").filter({ hasText: label });
}

test("local rows check by themselves", async ({ page }) => {
  const calls = recordChecks(page);
  await gotoApp(page, "with-rpc");
  await openSettings(page);

  const localModel = modelRow(page, "llama-server");
  const localNetwork = networkRow(page, "Local Anvil");
  await expect(localModel.getByRole("status")).toContainText("Connected");
  await expect(localModel.getByRole("status")).toContainText("Server reachable");
  await expect(localNetwork.getByRole("status")).toContainText("Connected");
  await expect(localNetwork.getByRole("status")).toContainText("verified");
  // Nothing to click on a row that checked itself and answered.
  await expect(localModel.getByRole("button", { name: /^Check/ })).toHaveCount(0);

  expect(calls).toContainEqual({ method: "CheckModelConnection", id: "mdl_local", automatic: true });
  expect(calls).toContainEqual({ method: "CheckRPCProfile", id: "rpc_anvil", automatic: true });
});

test("hosted rows show Check", async ({ page }) => {
  const calls = recordChecks(page);
  await gotoApp(page, "with-rpc");
  await openSettings(page);
  // Let the local rows finish, so any automatic call would already be in the log.
  await expect(modelRow(page, "llama-server").getByRole("status")).toContainText("Connected");
  await expect(networkRow(page, "Local Anvil").getByRole("status")).toContainText("Connected");

  const hosted = modelRow(page, "OpenRouter");
  const remoteNetwork = networkRow(page, "Public Sepolia endpoint");
  await expect(hosted.getByRole("status")).toHaveCount(0);
  await expect(remoteNetwork.getByRole("status")).toHaveCount(0);
  expect(calls.filter((c) => c.id === "mdl_or" || c.id === "rpc_sepolia")).toEqual([]);

  await hosted.getByRole("button", { name: "Check OpenRouter", exact: true }).click();
  await expect(hosted.getByRole("status")).toContainText("Connected");
  await expect(hosted.getByRole("status")).toContainText("API key accepted");
  await expect(hosted.getByRole("button", { name: "Check OpenRouter again", exact: true })).toBeVisible();

  await remoteNetwork.getByRole("button", { name: "Check Public Sepolia endpoint", exact: true }).click();
  await expect(remoteNetwork.getByRole("status")).toContainText("Connected");

  expect(calls).toContainEqual({ method: "CheckModelConnection", id: "mdl_or", automatic: false });
  expect(calls).toContainEqual({ method: "CheckRPCProfile", id: "rpc_sepolia", automatic: false });
  expect(calls.filter((c) => c.automatic && (c.id === "mdl_or" || c.id === "rpc_sepolia"))).toEqual([]);
});

test("a failed local check says why and offers Check again", async ({ page }) => {
  const calls = recordChecks(page);
  await gotoApp(page, "model-unreachable");
  await openSettings(page);
  const localModel = modelRow(page, "llama-server");
  await expect(localModel.getByRole("status")).toContainText("Nothing is answering at 127.0.0.1:8080.");
  await localModel.getByRole("button", { name: "Check llama-server again", exact: true }).click();
  await expect.poll(() => calls.filter((c) => c.id === "mdl_local").map((c) => c.automatic)).toEqual([true, false]);
  await expect(localModel.getByRole("status")).toContainText("Nothing is answering at 127.0.0.1:8080.");
});

// Go has the last word: it answers check_needs_click for a local row that leaves the Mac after all,
// such as a local server marked as forwarding to a provider. That row then waits for a click.
test("a local row that Go keeps for a click shows Check", async ({ page }) => {
  const calls = recordChecks(page);
  await gotoApp(page, "check-needs-click");
  await openSettings(page);
  const localModel = modelRow(page, "llama-server");
  const check = localModel.getByRole("button", { name: "Check llama-server", exact: true });
  await expect(check).toBeVisible();
  await expect(localModel.getByRole("status")).toHaveCount(0);
  await check.click();
  await expect(localModel.getByRole("status")).toContainText("Connected");
  expect(calls.filter((c) => c.id === "mdl_local").map((c) => c.automatic)).toEqual([true, false]);
});
