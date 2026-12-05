import { expect, test, type Page } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

const HOSTED = "Protect names in hosted chats";
const LOCAL_SWITCH = "Check chats with models on this Mac";
// Differs from the seeded contact only in the middle, so it looks like it.
const LOOKALIKE = "0x5aAe" + "1".repeat(31) + "BeAed";

function privacy(page: Page) {
  return page.locator("#settings-privacy");
}

async function openContactForm(page: Page): Promise<void> {
  await page.locator('.ni[data-view="contacts"]').click();
  await page.getByRole("button", { name: "New contact", exact: true }).click();
}

// A hosted default model: Privacy offers who runs the detector, never Off.
async function openHosted(page: Page, state = "default"): Promise<void> {
  await gotoApp(page, state, { params: { model: "hosted", dialogs: "accept" } });
  await openSettings(page);
}

test("a local default offers the local chats switch and nothing for hosted chats", async ({ page }) => {
  await gotoApp(page, "default");
  await openSettings(page);
  await expect(privacy(page).getByRole("switch", { name: LOCAL_SWITCH, exact: true })).not.toBeChecked();
  await expect(privacy(page).getByRole("radiogroup", { name: HOSTED })).toHaveCount(0);
});

test("a hosted default keeps protection on with no Off and no local switch", async ({ page }) => {
  await openHosted(page);
  const group = privacy(page).getByRole("radiogroup", { name: HOSTED, exact: true });
  await expect(group.getByRole("radio", { name: "Included with the app" })).toBeChecked();
  await expect(group.getByRole("radio", { name: "Off" })).toHaveCount(0);
  await expect(privacy(page).getByRole("switch")).toHaveCount(0);
  await expect(privacy(page)).toContainText("Privacy protection is running.");
});

test("no raw state words", async ({ page }) => {
  for (const state of ["default", "detector-own"]) {
    await gotoApp(page, state);
    await openSettings(page);
    const section = privacy(page);
    // The local chats switch waits for the detector view, so the view with Go's state word is here.
    await expect(section.getByRole("switch", { name: LOCAL_SWITCH, exact: true })).toBeEnabled();
    for (const word of ["unpaired", "untrusted", "mismatch", "unreachable", "scripts/", "start-helpers", "--detector"]) {
      await expect(section).not.toContainText(word);
    }
    await expect(section).not.toContainText("Hosted models stay blocked while this is off");
  }
});

test("no Check button", async ({ page }) => {
  await openHosted(page, "detector-own");
  await expect(privacy(page).getByRole("button", { name: "Pair", exact: true })).toBeVisible();
  await expect(privacy(page).getByRole("button", { name: /^Check/ })).toHaveCount(0);
});

test("Pair only in My own", async ({ page }) => {
  await openHosted(page);
  const group = privacy(page).getByRole("radiogroup", { name: HOSTED, exact: true });
  // The detector that comes with the app needs no pairing.
  await expect(group.getByRole("radio", { name: "Included with the app" })).toBeChecked();
  await expect(privacy(page).getByRole("button", { name: /^Pair/ })).toHaveCount(0);

  await group.getByRole("radio", { name: "My own" }).check();
  await privacy(page).getByRole("textbox", { name: "Your detector address", exact: true }).fill("127.0.0.1:42873");
  await privacy(page).getByRole("button", { name: `Use this address for ${HOSTED}`, exact: true }).click();
  await expect(privacy(page).getByRole("button", { name: "Pair", exact: true })).toBeVisible();
  await expect(privacy(page)).toContainText("Pair your own privacy detector before Access Layer uses it.");
});

// Go uses the port saved with the detector when Pair sends none, so a detector on another port pairs.
test("Pair uses the address set for the detector", async ({ page }) => {
  const pairs: string[] = [];
  page.on("console", (msg) => {
    const m = /pair port (\d+)/.exec(msg.text());
    if (m) {
      pairs.push(m[1] ?? "");
    }
  });
  await openHosted(page);
  await privacy(page).getByRole("radiogroup", { name: HOSTED, exact: true }).getByRole("radio", { name: "My own" }).check();
  await privacy(page).getByRole("textbox", { name: "Your detector address", exact: true }).fill("127.0.0.1:50000");
  await privacy(page).getByRole("button", { name: `Use this address for ${HOSTED}`, exact: true }).click();
  await privacy(page).getByRole("button", { name: "Pair", exact: true }).click();
  await expect(page.locator(".toast").filter({ hasText: "Your privacy detector is paired." })).toBeVisible();
  expect(pairs).toEqual(["50000"]);
});

// Go's status runs the live check of a paired own detector, so the Privacy section says when it
// does not answer, and a new address is checked again.
test("an own detector that does not answer says so", async ({ page }) => {
  await openHosted(page, "detector-own-down");
  const section = privacy(page);
  await expect(section).toContainText("Not answering");
  await expect(section).toContainText("Your own detector does not answer on 127.0.0.1. Start it, then try again.");
  await expect(section).not.toContainText("Your own privacy detector is set up.");

  await section.getByRole("textbox", { name: "Your detector address", exact: true }).fill("127.0.0.1:50000");
  await section.getByRole("button", { name: `Use this address for ${HOSTED}`, exact: true }).click();
  await expect(section).toContainText("Your own privacy detector is set up.");
  await expect(section).not.toContainText("Not answering");
});

// A detector that fails the key or the model check answers, so it is not "Not answering".
test("an own detector that holds another key says Not trusted", async ({ page }) => {
  await openHosted(page, "detector-own-untrusted");
  const section = privacy(page);
  await expect(section).toContainText("Not trusted");
  await expect(section).toContainText("The program on this port does not hold the pairing key, so nothing is sent to it.");
  await expect(section).not.toContainText("Not answering");
});

test("cancel shows Canceled", async ({ page }) => {
  await page.goto("/?state=default&shots=1&dialogs=decline");
  await openSettings(page);
  await openContactForm(page);
  const wallet = page.locator("#ctPane");
  await wallet.getByRole("textbox", { name: "Name", exact: true }).fill("Bob");
  await wallet.getByRole("textbox", { name: "Address", exact: true }).fill("0x" + "2".repeat(40));
  await wallet.getByRole("button", { name: "Add contact", exact: true }).click();
  const toast = page.locator(".toast").filter({ hasText: "Canceled. Nothing was sent." });
  await expect(toast).toBeVisible();
  // A neutral toast has no warning mark (the reference's .w class).
  await expect(toast).not.toHaveClass(/\bw\b/);
});

test("composer says Privacy protection is not running with Open Settings and no Code", async ({ page }) => {
  await gotoApp(page, "detector-unavailable");
  await page.locator("#ta").fill("Hello");
  await page.locator("#ta").press("Enter");
  const alert = page.locator(".composer-error");
  await expect(alert).toContainText("Privacy protection is not running");
  await expect(alert.getByRole("button", { name: "Open Settings", exact: true })).toBeVisible();
  await expect(alert).not.toContainText("Code");
  await expect(alert).not.toContainText("scripts/");
});

test("contact form hidden until New contact", async ({ page }) => {
  await gotoApp(page, "default");
  await page.locator('.ni[data-view="contacts"]').click();
  const wallet = page.locator("#ctPane");
  await expect(page.getByRole("button", { name: "New contact", exact: true })).toBeVisible();
  await expect(wallet.getByRole("textbox", { name: "Address", exact: true })).toHaveCount(0);
  await openContactForm(page);
  await expect(wallet.getByRole("textbox", { name: "Address", exact: true })).toBeVisible();
  await wallet.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(wallet.getByRole("textbox", { name: "Address", exact: true })).toHaveCount(0);
});

test("lookalike warning sits next to Address", async ({ page }) => {
  await page.goto("/?state=contacts&shots=1&dialogs=accept");
  await openSettings(page);
  await openContactForm(page);
  const wallet = page.locator("#ctPane");
  const address = wallet.getByRole("textbox", { name: "Address", exact: true });
  await wallet.getByRole("textbox", { name: "Name", exact: true }).fill("Alice again");
  await address.fill(LOOKALIKE);
  await wallet.getByRole("button", { name: "Add contact", exact: true }).click();
  await expect(address).toHaveAttribute("aria-invalid", "true");
  await expect(address).toHaveAccessibleDescription(/looks like the saved contact Alice/);
  // Changing the address clears the warning.
  await address.fill("0x" + "3".repeat(40));
  await expect(address).not.toHaveAttribute("aria-invalid", "true");
});

test("declined dialog keeps local chats checked", async ({ page }) => {
  await page.goto("/?state=local-chats-on&shots=1&dialogs=decline");
  await openSettings(page);
  const local = privacy(page).getByRole("switch", { name: LOCAL_SWITCH, exact: true });
  await expect(local).toBeChecked();
  await local.click();
  await expect(page.getByText("Canceled. Nothing changed.")).toBeVisible();
  await expect(local).toBeChecked();
});

// Go turns protection on when a hosted model becomes the default, with no switch to press.
test("making a hosted model the default turns protection on by itself", async ({ page }) => {
  await gotoApp(page, "default", { params: { dialogs: "accept" } });
  await openSettings(page);
  await expect(privacy(page).getByRole("switch", { name: LOCAL_SWITCH, exact: true })).toBeVisible();
  await page.locator("#settings-assistant").locator(".row").filter({ hasText: "OpenRouter" }).getByRole("button", { name: "Make default", exact: true }).click();
  const group = privacy(page).getByRole("radiogroup", { name: HOSTED, exact: true });
  await expect(group.getByRole("radio", { name: "Included with the app" })).toBeChecked();
  await expect(privacy(page)).toContainText("Privacy protection is running.", { timeout: 8000 });
});
