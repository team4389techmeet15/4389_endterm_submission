import { expect, test, type Page } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

const MODES = ["Included with the app", "My own", "Off"];
const TOR = "Hide my IP address with Tor";
const PAY = "Check payments before signing";
const CHAIN = "Verify chain data on this Mac";
const HOSTED = "Protect names in hosted chats";

// The mock backend logs each call that changes a service, so a test can see what the page asked for.
function consoleLines(page: Page): string[] {
  const lines: string[] = [];
  page.on("console", (msg) => lines.push(msg.text()));
  return lines;
}

function checks(page: Page) {
  return page.locator("#settings-checks");
}

// One service's row in Privacy and checks: its choices, state and the controls under it.
function serviceRow(page: Page, name: string) {
  return checks(page).locator(".row").filter({ has: page.getByRole("radiogroup", { name, exact: true }) });
}

test("Tor and chain data offer three modes, and the payment check offers the provider in place of Off", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  for (const name of [TOR, CHAIN]) {
    const group = checks(page).getByRole("radiogroup", { name, exact: true });
    await expect(group.getByRole("radio")).toHaveCount(3);
    for (const mode of MODES) {
      await expect(group.getByRole("radio", { name: mode, exact: true })).toBeVisible();
    }
  }
  const pay = checks(page).getByRole("radiogroup", { name: PAY, exact: true });
  await expect(pay.getByRole("radio")).toHaveCount(3);
  await expect(pay.getByRole("radio", { name: "RPC provider (remote)", exact: true })).toBeVisible();
  await expect(pay.getByRole("radio", { name: "Off", exact: true })).toHaveCount(0);
  // The saved mode is the one that is checked.
  await expect(checks(page).getByRole("radiogroup", { name: TOR, exact: true }).getByRole("radio", { name: "Off" })).toBeChecked();
  await expect(checks(page).getByRole("radiogroup", { name: PAY, exact: true }).getByRole("radio", { name: "Included with the app" })).toBeChecked();
  // The local test network is a network preset: it has no mode and no state row.
  await expect(page.getByRole("radiogroup", { name: "Local test network" })).toHaveCount(0);
});

test("My own shows an address field", async ({ page }) => {
  const lines = consoleLines(page);
  // The active network is Sepolia, so chain data can be checked on this Mac.
  await gotoApp(page, "with-rpc");
  await openSettings(page);
  const field = checks(page).getByRole("textbox", { name: "Your Tor address", exact: true });
  await expect(field).toHaveCount(0);
  await checks(page).getByRole("radiogroup", { name: TOR, exact: true }).getByRole("radio", { name: "My own" }).check();
  await expect(field).toBeVisible();
  // Choosing My own changes nothing until the address is used.
  expect(lines.filter((l) => l.includes("service mode tor"))).toEqual([]);
  await field.fill("127.0.0.1:9050");
  await checks(page).getByRole("button", { name: `Use this address for ${TOR}`, exact: true }).click();
  await expect.poll(() => lines.filter((l) => l.includes("service mode tor own 127.0.0.1:9050")).length).toBe(1);
  await expect(checks(page).getByRole("radiogroup", { name: TOR, exact: true }).getByRole("radio", { name: "My own" })).toBeChecked();

  // Chain data in My own is the light client of the active network, so it takes no address.
  await checks(page).getByRole("radiogroup", { name: CHAIN, exact: true }).getByRole("radio", { name: "My own" }).check();
  await expect.poll(() => lines.filter((l) => l.includes("service mode helios own")).length).toBe(1);
  await expect(checks(page).getByRole("textbox", { name: /chain data/i })).toHaveCount(0);
});

test("the payment check's provider choice is a radio, not a separate switch", async ({ page }) => {
  await gotoApp(page, "default", { params: { dialogs: "accept" } });
  await openSettings(page);
  const row = serviceRow(page, PAY);
  await expect(row.getByRole("switch")).toHaveCount(0);
  const pay = row.getByRole("radiogroup", { name: PAY, exact: true });
  await pay.getByRole("radio", { name: "RPC provider (remote)", exact: true }).check();
  await expect(pay.getByRole("radio", { name: "RPC provider (remote)", exact: true })).toBeChecked();
  await pay.getByRole("radio", { name: "Included with the app", exact: true }).check();
  await expect(pay.getByRole("radio", { name: "Included with the app", exact: true })).toBeChecked();
});

test("consensus picker has nothing selected", async ({ page }) => {
  const lines = consoleLines(page);
  await gotoApp(page, "with-rpc");
  await openSettings(page);
  const helios = checks(page).getByRole("radiogroup", { name: CHAIN, exact: true });
  await expect(helios.getByRole("radio", { name: "Off" })).toBeChecked();
  await helios.getByRole("radio", { name: "Included with the app" }).check();
  await expect(helios.getByRole("radio", { name: "Included with the app" })).toBeChecked();
  const picker = checks(page).getByRole("radiogroup", { name: "Consensus server", exact: true });
  await expect(picker.getByRole("radio").first()).toBeVisible();
  await expect(picker.getByRole("radio", { checked: true })).toHaveCount(0);
  expect(lines.filter((l) => l.includes("helios consensus"))).toEqual([]);
  await picker.getByRole("radio").first().check();
  await expect.poll(() => lines.filter((l) => l.includes("helios consensus")).length).toBe(1);
  await expect(picker.getByRole("radio", { checked: true })).toHaveCount(1);
});

test("stopped service shows Restart and calls restartService", async ({ page }) => {
  const lines = consoleLines(page);
  await gotoApp(page, "service-stopped");
  await openSettings(page);
  const restart = checks(page).getByRole("button", { name: "Restart Tor", exact: true });
  await expect(restart).toBeVisible();
  // A service that runs, or one that is off, has nothing to restart.
  await expect(checks(page).getByRole("button", { name: "Restart Payment simulator", exact: true })).toHaveCount(0);
  await expect(checks(page).getByRole("button", { name: "Restart Chain data check", exact: true })).toHaveCount(0);
  await restart.click();
  await expect.poll(() => lines.filter((l) => l.includes("restart service tor")).length).toBe(1);
  await expect(restart).toHaveCount(0);
  // Go answers with the host's state right after the restart, then the panel looks again.
  await expect(checks(page).getByText("Tor is starting. Nothing leaves this Mac until it is ready.")).toBeVisible();
  await expect(checks(page).getByText("Tor is running. Requests from this Mac go through Tor.")).toBeVisible({ timeout: 8000 });
});

test("My own detector takes only 127.0.0.1 and a port from 1024", async ({ page }) => {
  await gotoApp(page, "default", { params: { model: "hosted" } });
  await openSettings(page);
  const privacy = page.locator("#settings-privacy");
  await privacy.getByRole("radiogroup", { name: HOSTED, exact: true }).getByRole("radio", { name: "My own" }).check();
  const field = privacy.getByRole("textbox", { name: "Your detector address", exact: true });
  const use = privacy.getByRole("button", { name: `Use this address for ${HOSTED}`, exact: true });
  for (const addr of ["127.0.0.1:80", "[::1]:42873"]) {
    await field.fill(addr);
    await use.click();
    await expect(privacy).toContainText("Enter your own detector as 127.0.0.1 and a port from 1024.");
  }
  // Nothing was saved: the detector is not My own, so there is no Pair.
  await expect(privacy.getByRole("button", { name: /^Pair/ })).toHaveCount(0);
  await field.fill("127.0.0.1:50000");
  await use.click();
  await expect(privacy.getByRole("button", { name: "Pair", exact: true })).toBeVisible();
});

test("a failed restart says so in plain words", async ({ page }) => {
  await gotoApp(page, "restart-fails");
  await openSettings(page);
  await checks(page).getByRole("button", { name: "Restart Tor", exact: true }).click();
  const alert = checks(page).getByRole("alert");
  await expect(alert).toContainText("Tor could not restart. Try again in a moment.");
  await expect(alert).not.toContainText("Code");
  await expect(alert).not.toContainText("restart_failed");
});

test("chain data can be checked only on Sepolia", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  // No Sepolia network is active, so only Off can be chosen.
  const helios = checks(page).getByRole("radiogroup", { name: CHAIN, exact: true });
  await expect(helios.getByRole("radio", { name: "Off" })).toBeChecked();
  await expect(helios.getByRole("radio", { name: "Included with the app" })).toBeDisabled();
  await expect(helios.getByRole("radio", { name: "My own" })).toBeDisabled();
  await expect(checks(page)).toContainText("Only for the Sepolia test network.");
});

test("a payment check error opens Privacy and checks", async ({ page }) => {
  await gotoApp(page, "payment-sim-off");
  await page.locator('[data-chat="conv_gas"]').click();
  const alert = page.getByRole("alert").filter({ hasText: "Payment checks are off." });
  await expect(alert).toBeVisible();
  // The alert says what to do, and it gives its title once.
  await expect(alert).toContainText("Turn on payment checks in Settings, then review again.");
  expect((await alert.innerText()).split("Payment checks are off").length - 1).toBe(1);
  await alert.getByRole("button", { name: "Open Settings", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Settings", level: 1 })).toBeVisible();
  await expect(checks(page)).toBeInViewport();
});

// Go reports a service that was just turned on as starting, then ready. The mock does the same, so a
// page that needs a Starting state is tested against it.
test("turning on Tor or the payment simulator shows Starting first", async ({ page }) => {
  await gotoApp(page, "payment-sim-off");
  await openSettings(page);
  await checks(page).getByRole("radiogroup", { name: PAY, exact: true }).getByRole("radio", { name: "Included with the app" }).check();
  const pay = serviceRow(page, PAY);
  await expect(pay).toContainText("Starting");
  await expect(pay).toContainText("Ready", { timeout: 8000 });
  await checks(page).getByRole("radiogroup", { name: TOR, exact: true }).getByRole("radio", { name: "Included with the app" }).check();
  const tor = serviceRow(page, TOR);
  await expect(tor).toContainText("Starting");
  await expect(tor).toContainText("Tor is starting. Nothing leaves this Mac until it is ready.");
  await expect(tor).not.toContainText("Starting", { timeout: 8000 });
});
