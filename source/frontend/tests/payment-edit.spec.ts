import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

test("batch amounts and saved recipients replace the draft and simulate again", async ({ page }) => {
  await gotoApp(page, "payment-drafts", { sinkLock: true, params: { dialogs: "accept" } });
  await page.locator('[data-chat="conv_gas"]').click();
  const amount = page.getByLabel("Amount for payment 2", { exact: true });
  const hold = page.getByRole("button", { name: "Continue to wallet", exact: true });
  await expect(amount).toHaveValue("0.02");
  await expect(page.getByLabel("Payment totals", { exact: true })).toContainText("0.06 ETH");
  await amount.fill("0");
  await expect(amount).toHaveAttribute("aria-invalid", "true");
  await expect(hold).toBeDisabled();
  await amount.fill("0.04");
  await amount.press("Enter");
  await expect(amount).toHaveValue("0.04");
  await expect(page.locator(".rc-row.tot")).toContainText("0.080042 ETH");
  await expect(page.getByLabel("Payment totals", { exact: true })).toContainText("0.08 ETH");
  await expect(page.getByLabel("Amount for payment 1", { exact: true })).toHaveValue("0.01");
  await expect(page.getByLabel("Amount for payment 3", { exact: true })).toHaveValue("0.03");
  const recipient = page.getByLabel("Recipient for payment 2", { exact: true });
  const option = recipient.locator('option:not([value=""])').first();
  await expect(option).toBeAttached();
  const selectedID = await option.getAttribute("value");
  const selectedName = await option.textContent();
  await recipient.selectOption(selectedID!);
  await expect(recipient).toHaveValue(selectedID!);
  await expect(hold).toBeEnabled();
  await expect(page.locator(".batch-person").nth(1)).toContainText(selectedName!.split(" · ")[1]!);
  const slow = page.getByRole("button", { name: "Slow", exact: true });
  const fast = page.getByRole("button", { name: "Fast", exact: true });
  await slow.click();
  await expect(slow).toHaveAttribute("aria-pressed", "true");
  await expect(page.locator(".rc-row", { hasText: "Network fee" })).toContainText("0.0000221 ETH");
  await fast.click();
  await expect(fast).toHaveAttribute("aria-pressed", "true");
  await expect(page.locator(".rc-row", { hasText: "Network fee" })).toContainText("0.0000252 ETH");
  const methods = await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls);
  expect(methods.filter((m) => m === "RevisePaymentTransfer")).toHaveLength(2);
  expect(methods.filter((m) => m === "ApprovePayment")).toHaveLength(0);
  expect(await page.locator(".xp-b").evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
  for (const row of await page.locator(".batch-recipient").all()) {
    expect(await row.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
  }
  await page.screenshot({ path: "/private/tmp/verity-editable-batch.png" });
});

test("mixed-token totals retain separate units and omit incomplete USD totals", async ({ page }) => {
  await gotoApp(page, "payment-drafts", { params: { mixedTokens: "1" } });
  await page.locator('[data-chat="conv_gas"]').click();
  const totals = page.getByLabel("Payment totals", { exact: true });
  await expect(totals).toContainText("0.03 ETH");
  await expect(totals).toContainText("0.03 USDC");
  await expect(totals).toContainText("3 payments");
  await expect(totals).toContainText("Combined USD estimate unavailable");
  await expect(page.locator(".rc-row.tot")).toHaveCount(0);
});
