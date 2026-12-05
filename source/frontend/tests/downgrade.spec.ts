import { expect, test, type Page } from "@playwright/test";
import { openSettings } from "./helpers";

// Design 4.4: a change that lowers privacy waits for a system dialog. dialogs=decline answers every
// simulated dialog with Cancel, dialogs=ask shows each one so the test can read and answer it.

async function open(page: Page, state: string, dialogs: "ask" | "decline"): Promise<void> {
  await page.goto(`/?state=${state}&shots=1&dialogs=${dialogs}`);
  await openSettings(page);
}

function checks(page: Page) {
  return page.locator("#settings-checks");
}

function torModes(page: Page) {
  return checks(page).getByRole("radiogroup", { name: "Hide my IP address with Tor", exact: true });
}

test("declined dialog keeps Tor on", async ({ page }) => {
  await open(page, "tor-on", "decline");
  const modes = torModes(page);
  await expect(modes.getByRole("radio", { name: "Included with the app" })).toBeChecked();
  await modes.getByRole("radio", { name: "Off" }).check();
  await expect(page.getByText("Canceled. Nothing changed.")).toBeVisible();
  await expect(modes.getByRole("radio", { name: "Included with the app" })).toBeChecked();
});

test("declined dialog keeps the bundled Tor", async ({ page }) => {
  await open(page, "tor-on", "decline");
  const modes = torModes(page);
  await modes.getByRole("radio", { name: "My own" }).check();
  await checks(page).getByRole("textbox", { name: "Your Tor address", exact: true }).fill("127.0.0.1:9050");
  await checks(page).getByRole("button", { name: "Use this address for Hide my IP address with Tor", exact: true }).click();
  await expect(page.getByText("Canceled. Nothing changed.")).toBeVisible();
  await expect(modes.getByRole("radio", { name: "Included with the app" })).toBeChecked();
  await expect(checks(page).getByRole("textbox", { name: "Your Tor address", exact: true })).toHaveCount(0);
});

test("declined dialog keeps payments checked on this Mac", async ({ page }) => {
  await open(page, "default", "decline");
  const pay = checks(page).getByRole("radiogroup", { name: "Check payments before signing", exact: true });
  await pay.getByRole("radio", { name: "RPC provider (remote)", exact: true }).check();
  await expect(page.getByText("Canceled. Nothing changed.")).toBeVisible();
  await expect(pay.getByRole("radio", { name: "Included with the app", exact: true })).toBeChecked();
});

test("the dialog names the change and Change applies it", async ({ page }) => {
  await open(page, "tor-on", "ask");
  const modes = torModes(page);
  await modes.getByRole("radio", { name: "Off" }).check();
  const dialog = page.getByRole("alertdialog", { name: "Turn off Tor?" });
  await expect(dialog).toBeVisible();
  await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(modes.getByRole("radio", { name: "Included with the app" })).toBeChecked();

  await modes.getByRole("radio", { name: "Off" }).check();
  await dialog.getByRole("button", { name: "Change", exact: true }).click();
  await expect(modes.getByRole("radio", { name: "Off" })).toBeChecked();
});

test("turning Tor on asks nothing", async ({ page }) => {
  await open(page, "default", "ask");
  const modes = torModes(page);
  await modes.getByRole("radio", { name: "Included with the app" }).check();
  await expect(modes.getByRole("radio", { name: "Included with the app" })).toBeChecked();
  await expect(page.getByRole("alertdialog")).toHaveCount(0);
});
