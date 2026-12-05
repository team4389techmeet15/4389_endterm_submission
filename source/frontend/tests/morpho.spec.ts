import { expect, test, type Page } from "@playwright/test";

// The Morpho wallet section (DA-100) on the mock backend (src/dev/mockBackend.ts): your
// positions with rates and health, vaults (an own vault), markets with rates, creation,
// managing your vault, history, and an action that opens the review and then the wallet.

async function openMorpho(page: Page) {
  await page.goto("/?state=grants&shots=1&dialogs=accept");
  await page.locator('.ni[data-view="overview"]').click();
  await page.locator('.protocol-tabs').getByRole('button', { name: 'Morpho', exact: true }).click();
  const panel = page.getByRole("region", { name: "Morpho" });
  await expect(panel).toBeVisible();
  await expect(panel.getByText(/Read at block 7412930/)).toBeVisible();
  return panel;
}

test("the Morpho section shows positions with rates, vaults, markets, and history", async ({ page }) => {
  const panel = await openMorpho(page);
  const positions = panel.locator(".panel", { hasText: "Your positions" });
  const row = positions.getByRole("row", { name: /weth-usdc/ });
  await expect(row).toContainText("5 USDC");
  await expect(row).toContainText("0.82% / year");
  await expect(row).toContainText("4.10% / year");
  await expect(row).toContainText("4.65");
  await expect(row).toContainText("348.83 USDC per WETH");
  await expect(panel.getByRole("row", { name: /My Vault/ })).toContainText("yours");
  await expect(panel.locator(".panel", { hasText: "Markets" }).getByRole("row", { name: /weth-usdc/ })).toContainText("1624.05");
  await expect(panel.getByRole("combobox", { name: "New market" })).toBeVisible();
  await expect(panel.getByText("Manage your vault")).toBeVisible();
  await expect(panel.getByText(/supply on weth-usdc: confirmed/)).toBeVisible();
});

test("a Morpho action opens the review and then the wallet", async ({ page }) => {
  const panel = await openMorpho(page);
  await panel.getByRole("textbox", { name: /Amount/ }).first().fill("5");
  await panel.getByRole("button", { name: "Review" }).first().click();
  await expect(panel.getByRole("status").first()).toContainText("Opened your browser wallet");
});
