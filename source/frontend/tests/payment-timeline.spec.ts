import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

test("recorded timeline entries and long hashes fit desktop and narrow drawers", async ({ page }) => {
  await gotoApp(page, "transfer-effects", { sinkLock: true });
  await page.locator('[data-chat="conv_gas"]').click();
  await page.locator(".txmini").click();
  await expect(page.locator(".payment-timeline")).toContainText("Payment confirmed");
  await page.evaluate(async () => {
    const { store, loadConversation } = await import("/src/state/app.ts");
    await loadConversation("conv_gas");
    const { paymentPane } = await import("/src/verity/paymentState.ts");
    const reviewId = paymentPane.get().reviewId;
    const txHash = `0x${"f".repeat(64)}`;
    const base = { reviewId, afterTurnSeq: 1, followUp: "none" as const, followUpAllowed: false, createdAtMs: Date.now() };
    store.set((s) => ({ events: { ...s.events, conv_gas: [
      { ...base, id: "overflow-approved", kind: "approved", text: `You approved the payment of draft D2. Your wallet opened to sign it: 0.05 ETH to ${txHash}; 0.005 ETH to ${txHash}.` },
      { ...base, id: "overflow-submitted", kind: "submitted", text: `The payment of draft D2 was sent as transaction ${txHash}. Waiting for confirmation.`, txHash },
      { ...base, id: "overflow-confirmed", kind: "confirmed", text: `Confirmed transaction ${txHash} for recipient 0x61B8ab8b0Bbc20D45519b78D7FA3B723dDdF57A9.` },
    ] } }));
  });
  const timeline = page.locator(".payment-timeline");
  await expect(timeline).toContainText("Approved · wallet opened for signing");
  await expect(timeline).toContainText("Submitted to the network");
  await expect(timeline).not.toContainText("You approved the payment of draft");
  for (const width of [1652, 458]) {
    await page.setViewportSize({ width, height: 1064 });
    await timeline.scrollIntoViewIfNeeded();
    await expect(timeline.locator(".tl-i")).toHaveCount(3);
    await expect(timeline).toContainText(`0x${"f".repeat(64)}`);
    await expect.poll(() => page.locator(".xp-b").evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
    for (const entry of await timeline.locator(".tl-i").all()) {
      expect(await entry.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
    }
  }
  await page.screenshot({ path: "/private/tmp/verity-timeline-fixed.png" });
});
