import { expect, test } from "@playwright/test";

// DA-83: Settings, Privacy and checks has the switch for the wallet browser through Tor, on its own
// and apart from the relay.
test("the wallet browser through Tor has its own switch", async ({ page }) => {
  await page.goto("/?state=tor-on&shots=1&dialogs=accept");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /Settings/ }).click();
  const toggle = page.getByRole("switch", { name: "Open the wallet browser through Tor" });
  await expect(toggle).not.toBeChecked();
  await toggle.click();
  await expect(toggle).toBeChecked();
  await expect(page.getByText("A separate browser profile whose traffic, your wallet included, goes through the app's Tor.")).toBeVisible();
  // The relay stays as it was: it follows the app's Tor, not this switch.
  await expect(page.getByRole("region", { name: "How to start" })).toBeVisible();
});
