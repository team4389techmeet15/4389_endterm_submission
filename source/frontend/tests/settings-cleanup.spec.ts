import { expect, test } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

test("Settings has no Appearance or Help card, and Help has its own page", async ({ page }) => {
  await gotoApp(page, "with-rpc");
  await openSettings(page);
  await expect(page.getByRole("heading", { name: "Appearance" })).toHaveCount(0);
  await expect(page.locator("#stPage #stHelp")).toHaveCount(0);
  await page.locator("header.top").getByRole("button", { name: "Help", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Help", level: 1 })).toBeVisible();
  await expect(page.getByText("How grants work")).toBeVisible();
});

test("the account address shows its first and last four characters", async ({ page }) => {
  await gotoApp(page, "with-rpc");
  await openSettings(page);
  const address = page.locator("#stPage .sc-acct small");
  await expect(address).toHaveText(/^0x[0-9a-fA-F]{4}…[0-9a-fA-F]{4}$/);
});
