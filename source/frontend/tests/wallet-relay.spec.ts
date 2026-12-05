import { expect, test } from "@playwright/test";

const settings = async (page: import("@playwright/test").Page, state: string) => {
  await page.goto(`/?state=${state}&shots=1&dialogs=accept`);
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /Settings/ }).click();
};

// DA-79: while the app's Tor is on, Settings shows the relay address for Sepolia, with the
// chain in its path, what it does without Tor and on another network, and its record.
test("the wallet relay shows its Sepolia address and its record while Tor is on", async ({ page }) => {
  await settings(page, "tor-on");
  const relay = page.getByRole("region", { name: "How to start" });
  // The screen shortens the key in the path; the title and Copy keep the whole address.
  const address = relay.locator(".relay-url-text");
  await expect(address).toHaveAttribute("title", /^http:\/\/127\.0\.0\.1:42871\/rpc\/11155111\/[0-9a-f]{64}$/);
  await expect(address).toHaveText(/^http:\/\/127\.0\.0\.1:42871\/rpc\/11155111\/[0-9a-f]{8}…[0-9a-f]{6}$/);
  await expect(relay.getByRole("button", { name: "Copy", exact: true })).toBeVisible();
  await expect(page.getByText("works while this app's network is Sepolia")).toBeVisible();
  await expect(page.getByText("If you turn Tor off, the relay sends your wallet's requests directly")).toBeVisible();
  await page.getByRole("button", { name: "Wallet relay activity" }).click();
  await expect(page.getByText("Wallet RPC reads (relay)")).toBeVisible();
  await expect(page.getByText("sepolia.example").first()).toBeVisible();
});

// The relay does not depend on the wallet browser's own Tor switch. It shows when Tor is turned
// on and hides again when Tor is turned off.
test("the wallet relay follows the app's Tor and needs no browser switch", async ({ page }) => {
  await settings(page, "default");
  const tor = page.locator("#settings-checks").getByRole("radiogroup", { name: "Hide my IP address with Tor", exact: true });
  await expect(tor.getByRole("radio", { name: "Off" })).toBeChecked();
  await tor.getByRole("radio", { name: "Included with the app" }).check();
  await expect(page.getByRole("region", { name: "How to start" })).toBeVisible();
  await tor.getByRole("radio", { name: "Off" }).check(); // the turn-off dialog is accepted
  await expect(tor.getByRole("radio", { name: "Off" })).toBeChecked();
  await expect(page.getByRole("region", { name: "How to start" })).toHaveCount(0);
});
