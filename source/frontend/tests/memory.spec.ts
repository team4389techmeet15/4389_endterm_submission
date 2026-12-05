import { expect, test } from "@playwright/test";

// The default asset is the one saved preference left on screen; it lives on the Wallet page.
test("the Wallet page saves the default asset", async ({ page }) => {
  await page.goto("/?state=ready&shots=1&dialogs=accept");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const section = page.getByRole("region", { name: "Payments", exact: true });
  const asset = section.getByRole("button", { name: "Default asset", exact: true });
  await expect(asset).toBeVisible();
  await asset.click();
  await section.locator(".ddm").getByRole("button", { name: "USDC", exact: true }).click();
  await expect(page.getByText("Default asset saved.")).toBeVisible();
  await expect(asset).toHaveText("USDC");
  // Settings has no Memory card any more.
  await page.locator('.sacct-gear').click();
  await expect(page.getByRole("heading", { name: "Memory", level: 2 })).toHaveCount(0);
});
