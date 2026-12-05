import { expect, test, type Page } from "@playwright/test";

// Payment lifecycle on the mock "payment" scenarios (src/dev/mockBackend.ts). conv_gas holds one
// proposal of 0.01 ETH. dialogs=accept answers the native approval dialog, and opms sets how long
// the wallet takes to answer.
async function openPayment(page: Page, state: string): Promise<void> {
  await page.goto(`/?state=${state}&shots=1&dialogs=accept&opms=300`);
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
}

async function holdConfirm(page: Page): Promise<void> {
  const button = page.getByRole("button", { name: "Continue to wallet" });
  await expect(button).toBeEnabled();
  await button.press("Space", { delay: 1100 });
  await expect.poll(() => page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls.filter((method) => method === "ApprovePayment").length)).toBe(1);
}

test("settlement line appears in its chat only", async ({ page }) => {
  await openPayment(page, "payment");
  await holdConfirm(page);
  await expect(page.getByRole("log", { name: "Messages" })).toBeVisible();

  await page.locator('[data-chat="conv_gas"]').click();
  const log = page.getByRole("log", { name: "Messages" });
  await expect(log.locator(".txmini:not(.ask)")).toHaveCount(1);
  await expect(log.locator(".txmini:not(.ask)")).toContainText("Paid 0.01 ETH");
  await expect(log.locator(".txmini:not(.ask) .pill")).toHaveText("Succeeded");

  await page.locator('[data-chat="conv_6963"]').click();
  await expect(page.getByRole("heading", { name: "Summarize EIP-6963", level: 1 })).toBeVisible();
  await expect(page.getByRole("log", { name: "Messages" })).toBeVisible();
  await expect(page.getByText("Payment submitted")).toHaveCount(0);
  await expect(page.getByText("Payment settled")).toHaveCount(0);
});

test("a contract recipient needs the tick before the wallet opens", async ({ page }) => {
  await openPayment(page, "payment-contract");
  const go = page.getByRole("button", { name: "Continue to wallet" });
  await expect(go).toBeDisabled();
  await page.getByRole("checkbox", { name: "I confirm I intend to send funds to this smart contract" }).check();
  await holdConfirm(page);
  await expect(page.getByRole("log", { name: "Messages" })).toBeVisible();
});

test("rejected payment shows Not sent", async ({ page }) => {
  await openPayment(page, "payment-rejected");
  await holdConfirm(page);
  await expect(page.getByRole("log", { name: "Messages" })).toBeVisible();

  await page.locator('[data-chat="conv_gas"]').click();
  const log = page.getByRole("log", { name: "Messages" });
  await expect(log.locator(".txmini .pill", { hasText: "Not sent" })).toBeVisible();
  await expect(log.getByText("Payment submitted")).toHaveCount(0);
  await expect(log.getByText("Payment settled")).toHaveCount(0);
});

// Fees that rose after a review now show as an expired review (DA-45): the wallet stays shut
// until Refresh simulation gives a new review.
test("an expired review needs Refresh simulation before the wallet opens", async ({ page }) => {
  await page.clock.install();
  await openPayment(page, "payment");
  const go = page.getByRole("button", { name: "Continue to wallet" });
  await expect(go).toBeEnabled();

  await page.clock.fastForward("10:00");
  await expect(page.getByText("Review expired")).toBeVisible();
  await expect(go).toBeDisabled();
  await page.getByRole("button", { name: "Refresh simulation" }).click();

  await expect(page.getByText("Review expired")).toHaveCount(0);
  await holdConfirm(page);
  await expect(page.getByRole("log", { name: "Messages" })).toBeVisible();
});

test("replaced payment names what replaced it", async ({ page }) => {
  await openPayment(page, "payment-cancelled");
  await holdConfirm(page);
  await expect(page.getByRole("log", { name: "Messages" })).toBeVisible();

  await page.locator('[data-chat="conv_gas"]').click();
  const log = page.getByRole("log", { name: "Messages" });
  const line = log.locator(".txmini:not(.ask)");
  await expect(line).toBeVisible();
  await expect(line).toContainText("Replaced");
  await expect(log.getByText("Payment settled")).toHaveCount(0);
});

// A payment that ends without a receipt leaves Go's list of active payments.
for (const ended of [
  { state: "payment-dropped", label: "Dropped", text: "Payment not found on chain. Your wallet did not send it, or the network dropped it." },
  { state: "payment-cancel", label: "Cancelled", text: "Payment cancelled" },
]) {
  test(`${ended.state}: the chat says so and keeps saying so after leaving it`, async ({ page }) => {
    await openPayment(page, ended.state);
    await holdConfirm(page);
    await expect(page.getByRole("log", { name: "Messages" })).toBeVisible();
    await expect(page.getByRole("log", { name: "Messages" }).locator(".txmini .pill", { hasText: ended.label })).toBeVisible();
    await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
    await page.locator('[data-chat="conv_gas"]').click();
    const log = page.getByRole("log", { name: "Messages" });
    await expect(log.locator(".txmini .pill", { hasText: ended.label })).toBeVisible();
    await expect(log.getByText("Payment settled")).toHaveCount(0);
  });
}

test("a tracking notice that arrives twice adds one chat line", async ({ page }) => {
  await page.goto("/?state=payment-rejected&shots=1&dialogs=accept&opms=300&repeatNotices=1");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await holdConfirm(page);
  await expect(page.getByRole("log", { name: "Messages" })).toBeVisible();

  await page.locator('[data-chat="conv_gas"]').click();
  const log = page.getByRole("log", { name: "Messages" });
  await expect(log.locator(".txmini .pill", { hasText: "Not sent" })).toBeVisible();
  await expect(log.locator(".txmini .pill", { hasText: "Not sent" })).toHaveCount(1);
});

// A review that went out of date at the check before the wallet opens as a pop-up, which
// the user sees wherever the panel is scrolled; Refresh simulation there gives a new review.
test("a review that changed before the wallet opens as a pop-up", async ({ page }) => {
  await openPayment(page, "payment-nonce-changed");
  await holdConfirm(page);
  const popup = page.getByRole("dialog", { name: "Another transaction left this account after the review." });
  await expect(popup).toBeVisible();
  await popup.getByRole("button", { name: "Refresh simulation" }).click();
  await expect(popup).toHaveCount(0);
  // The refreshed review opens the wallet: a second ApprovePayment, with no pop-up.
  const go = page.getByRole("button", { name: "Continue to wallet" });
  await expect(go).toBeEnabled();
  await go.press("Space", { delay: 1100 });
  await expect.poll(() => page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls.filter((m) => m === "ApprovePayment").length)).toBe(2);
  await expect(popup).toHaveCount(0);
});
