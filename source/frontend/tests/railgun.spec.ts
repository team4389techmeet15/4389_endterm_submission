import { expect, test } from "@playwright/test";

// DA-80 and DA-81: the Private wallet panel shows the private history and the tracked
// shield after the wallet sent it, on the enabled Settings card where the operation runs.
test("the private wallet shows a sent shield and the private history", async ({ page }) => {
  await page.goto("/?state=grants&shots=1&dialogs=accept&opms=200");
  const nav = page.getByRole("navigation", { name: "Sections" });
  // Leaving Settings and coming back reads the panel again from Go.
  const reopenWallet = async () => {
    // Leave only after the operation the last click started has finished.
    await expect(page.getByRole("region", { name: "Private wallet" }).locator('[aria-busy="true"]')).toHaveCount(0);
    await nav.getByRole("button", { name: "Contacts" }).click();
    await page.locator('.sacct-gear').click();
  };
  await page.locator('.sacct-gear').click();
  await page.getByRole("button", { name: "Turn on private payments" }).click();
  await page.getByRole("button", { name: "Create private wallet" }).click();
  await page.getByRole("button", { name: "Sync private wallet" }).click();
  await reopenWallet();
  await page.getByLabel("Amount to shield").fill("0.01");
  await page.getByRole("button", { name: "Shield", exact: true }).click();
  await reopenWallet();

  const banner = page.getByRole("status").filter({ hasText: "Shield of 0.01" });
  await expect(banner).toContainText("Sent");
  await expect(banner).toContainText("Waiting for it to be mined on Sepolia.");
  await expect(banner.getByRole("button", { name: /on Etherscan/ })).toBeVisible();

  // A second shield does not hide the first, which the app still follows (DA-81).
  await page.getByLabel("Amount to shield").fill("0.02");
  await page.getByRole("button", { name: "Shield", exact: true }).click();
  await reopenWallet();
  await expect(page.getByRole("status").filter({ hasText: "Shield of 0.02" })).toContainText("Sent");
  await expect(page.getByRole("status").filter({ hasText: "Shield of 0.01" })).toContainText("Sent");

  await page.getByRole("button", { name: "Show private history" }).click();
  const history = page.getByRole("list", { name: "Private history" });
  await expect(history).toContainText("0.00975 WETH");
  await expect(history).toContainText("Proof of Innocence valid");
});
