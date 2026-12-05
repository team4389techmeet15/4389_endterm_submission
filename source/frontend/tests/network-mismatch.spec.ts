import { expect, test } from "@playwright/test";

// The mock "l2-wallet" scenario (src/dev/mockBackend.ts) has the wallet on Base Sepolia,
// while the app's active network is Sepolia and Base Sepolia is saved but not active.
test("a wallet on another network shows a warning that can switch the app", async ({ page }) => {
  await page.goto("/?state=l2-wallet&shots=1&dialogs=accept");
  const title = page.getByText("Your wallet and the app use different networks");
  await expect(title).toBeVisible();
  await expect(page.getByText("Your wallet is on Base Sepolia, and the app uses Sepolia.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Switch wallet to Sepolia" })).toBeVisible();
  await page.getByRole("button", { name: "Use Base Sepolia in the app" }).click();
  await expect(title).toHaveCount(0);

  // On the L2 that is now active, the grant form offers only an x402 budget.
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const grants = page.getByRole("region", { name: "Grants" });
  await grants.getByRole("button", { name: "New grant" }).click();
  await expect(grants.locator("#gForm .seg button")).toHaveText(["x402 budget"]);
  await expect(grants.getByText("On this network, only x402 budgets are available.")).toBeVisible();
});

test("no warning when the wallet and the app use the same network", async ({ page }) => {
  await page.goto("/?state=grants&shots=1&dialogs=accept");
  await expect(page.getByRole("navigation", { name: "Sections" })).toBeVisible();
  await expect(page.getByText("Your wallet and the app use different networks")).toHaveCount(0);
});
