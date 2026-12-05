import { expect, test } from "@playwright/test";

// Codes from Go and the bridge page reach the window as plain sentences, never as the
// code itself (src/lib/codes.ts, src/lib/errors.ts).

test("a payment link proposal shows its warnings as sentences", async ({ page }) => {
  await page.goto("/?state=payment-link&shots=1");
  await page.locator('[data-chat="conv_gas"]').click();
  const proposals = page.locator(".chat-payments");
  await expect(proposals.getByText("This payment link names no network, so it is read as the active network.")).toBeVisible();
  await expect(proposals.getByText("This payment link sets network fees. The app ignores them, and your wallet sets the fee.")).toBeVisible();
  await expect(proposals.getByText(/link_chain_assumed|link_fee_ignored/)).toHaveCount(0);
});

test("a contract call that the bridge page refused says so in words", async ({ page }) => {
  await page.goto("/?state=wallet-connected&shots=1&outcome=sign_call:error:payload_view_mismatch");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const banner = page.getByRole("alert").filter({ hasText: "The contract call request failed" });
  await expect(banner).toContainText(
    "The browser page found that the request did not match what you reviewed, so it did not ask your wallet. Nothing was sent."
  );
  await expect(banner).not.toContainText("payload_view_mismatch");
});

test("a refused revoke says what to do, without its code", async ({ page }) => {
  await page.goto("/?state=allowances&shots=1&dialogs=accept&revokeError=allowance_revoking");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();
  await panel.getByRole("list", { name: "Allowances" }).getByRole("button", { name: "Revoke" }).first().click();
  await expect(panel.getByText("A revoke of this allowance is already on its way. Wait until it is done, then check the allowances again.")).toBeVisible();
  await expect(panel.getByText(/Code: |allowance_revoking/)).toHaveCount(0);
});

test("a batch of calls that the wallet cannot send together matches the one-at-a-time offer", async ({ page }) => {
  await page.goto("/?state=wallet-connected&shots=1&outcome=send_calls:atomic_unsupported");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const banner = page.getByRole("status").filter({ hasText: "Your wallet cannot send these together" });
  await expect(banner).toContainText(
    "They will go one at a time. If one fails, the ones before it stay done. Verity asks you before the first one opens."
  );
  await expect(page.getByText("Choose a wallet that supports atomic batch payments.")).toHaveCount(0);
});
