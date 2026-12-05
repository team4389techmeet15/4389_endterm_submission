import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

const calls = (page: Page) => page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls);

test("multiple drafts open together without draft selection and approve once", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await gotoApp(page, "payment-drafts", { sinkLock: true, params: { dialogs: "accept", opms: "300" } });
  await page.locator('[data-chat="conv_gas"]').click();
  const review = page.getByRole("region", { name: "Review transfer", exact: true });
  await expect(page.locator(".xp-h")).toContainText("Review 3 payments");
  await expect(review.locator(".batch-recipient")).toHaveCount(3);
  await expect(page.locator(".txmini.ask")).toHaveCount(1);
  for (const [index, amount] of ["0.01 ETH", "0.02 ETH", "0.03 ETH"].entries()) {
    await expect(review.getByLabel(`Amount for payment ${index + 1}`)).toHaveValue(amount.replace(" ETH", ""));
  }
  await expect(review.locator(".rc-row.tot")).toContainText("0.060042 ETH");
  await expect(page.getByRole("group", { name: "Draft reviews" })).toHaveCount(0);
  await expect(page.getByRole("heading", { name: "Payment drafts", exact: true })).toHaveCount(0);
  expect((await calls(page)).filter((m) => m === "ApprovePayment")).toHaveLength(0);
  const hold = page.getByRole("button", { name: "Continue to wallet", exact: true });
  await expect(hold).toHaveText("Hold to send all 3");
  await page.screenshot({ path: "/private/tmp/verity-batch-review.png" });
  await hold.press("Space", { delay: 1100 });
  await expect.poll(async () => (await calls(page)).filter((m) => m === "ApprovePayment").length).toBe(1);
  const receipt = page.getByRole("region", { name: "Payment receipt", exact: true });
  await expect(receipt).toBeVisible();
  await expect(receipt).toContainText("ETH batch · 3 transfers");
  await expect(receipt.locator(".receipt-subtotal")).toContainText("0.06 ETH");
  await expect(receipt.locator(".receipt-total")).toContainText("0.060021 ETH");
  await page.screenshot({ path: "/private/tmp/verity-batch-receipt.png" });
});

test("payment traces and Record controls show in chat next to the status card", async ({ page }) => {
  await gotoApp(page, "payment", { params: { dialogs: "accept", opms: "300" } });
  await page.locator('[data-chat="conv_gas"]').click();
  // The conversation's own load would replace events set before it finished.
  await expect(page.getByRole("log", { name: "Messages" }).locator(".m-a").first()).toBeVisible();
  await page.evaluate(async () => {
    const { store, loadConversation } = await import("/src/state/app.ts");
    await loadConversation("conv_gas");
    store.set((s) => ({ events: { ...s.events, conv_gas: [
      { id: "trace-created", kind: "draft_created", text: "Draft D1 saved for your review: 0.01 ETH.", afterTurnSeq: 1, followUp: "none", followUpAllowed: false, createdAtMs: Date.now() },
      { id: "trace-approved", kind: "approved", text: "You approved the payment of draft D1. Your wallet opened to sign it.", reviewId: "trace-review", afterTurnSeq: 1, followUp: "none", followUpAllowed: false, createdAtMs: Date.now() },
      { id: "trace-not-sent", kind: "not_sent", text: "The payment of draft D1 was not sent by your wallet.", reviewId: "trace-review", afterTurnSeq: 1, followUp: "none", followUpAllowed: false, createdAtMs: Date.now() },
    ] } }));
  });
  const log = page.getByRole("log", { name: "Messages" });
  await expect(log.getByRole("button", { name: "Record", exact: true }).first()).toBeVisible();
  await expect(log.locator(".event-text", { hasText: "Draft D1 saved for your review" })).toBeVisible();
  await expect(log.locator(".event-text", { hasText: "Your wallet opened to sign it" })).toBeVisible();
  await expect(log.locator(".txmini .pill", { hasText: "Not sent" })).toBeVisible();
});

test("one payment can be removed from a batch review and the rest are reviewed again", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await gotoApp(page, "payment-drafts", { sinkLock: true, params: { dialogs: "accept", opms: "300" } });
  await page.locator('[data-chat="conv_gas"]').click();
  const review = page.getByRole("region", { name: "Review transfer", exact: true });
  await expect(review.locator(".batch-recipient")).toHaveCount(3);
  // Payments 2 and 3 are the two calls of one draft, so their buttons say they go together.
  await expect(review.getByRole("button", { name: "Remove payments 2 and 3", exact: true })).toHaveCount(2);
  await review.getByRole("button", { name: "Remove payment 1", exact: true }).click();
  await expect(page.locator(".xp-h")).toContainText("Review 2 payments");
  await expect(review.locator(".batch-recipient")).toHaveCount(2);
  await expect(review.getByLabel("Amount for payment 1")).toHaveValue("0.02");
  await expect(review.getByLabel("Amount for payment 2")).toHaveValue("0.03");
  // Both remaining payments are one draft, so only Discard all can remove them.
  await expect(review.locator(".leg-remove")).toHaveCount(0);
  await expect(review.getByRole("button", { name: "Discard all", exact: true })).toBeVisible();
  expect((await calls(page)).filter((m) => m === "DiscardPayment")).toHaveLength(1);
});
