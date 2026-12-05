import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

// The latest reply that used the private wallet shows its live state: the newest shield, here
// one the wallet failed, and the sync its balances come from, until the scan completes.
// An earlier private wallet reply shows no second card.
test("a chat reply shows the private wallet's shield and sync state", async ({ page }) => {
  await gotoApp(page, "railgun-sync");
  await page.getByRole("button", { name: /Private wallet setup/ }).click();
  await expect(page.locator(".rg-card")).toHaveCount(1);
  const card = page.locator(".m-a").last().locator(".rg-card");
  await expect(card.locator('[data-railgun-sync="fail"]')).toContainText("Shield of 10 USDC failed");
  await expect(card.locator('[data-railgun-sync="fail"]')).toContainText("The wallet did not send it.");
  await expect(card.locator('[data-railgun-sync="run"]')).toContainText("Syncing private wallet");
  await expect(card.locator('[data-railgun-sync="ok"]')).toContainText("Private wallet synced", { timeout: 15_000 });
  await expect(card.getByRole("progressbar", { name: "Private wallet synced" })).toHaveAttribute("aria-valuenow", "100");
});

// The top bar shows the private wallet's sync on every page, with no click needed, and opens
// the Settings card, which shows the same progress row.
test("the top bar shows the private wallet sync progress", async ({ page }) => {
  await gotoApp(page, "railgun-sync");
  const chip = page.locator("#privateSyncBtn");
  await expect(chip).toContainText(/Syncing\s*\d+%/);
  await expect(chip).toContainText("Synced", { timeout: 20_000 });
  await chip.click();
  await expect(page.locator('#settings-private-wallet [data-railgun-sync="ok"]')).toContainText("Private wallet synced");
});
