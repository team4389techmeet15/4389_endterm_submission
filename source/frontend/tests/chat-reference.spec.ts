import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

test("send recipient chip selects a saved address", async ({ page }) => {
  await page.addInitScript(() => Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: async (text: string) => { (window as unknown as { copiedReply: string }).copiedReply = text; } } }));
  await gotoApp(page, "contacts");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.locator("#paymentsBtn")).toHaveCount(0);
  await expect(page.locator(".brand .metallic-logo")).toHaveClass(/ready/);
  const input = page.getByRole("textbox", { name: "Message", exact: true });
  await input.fill("/send");
  await input.press("Enter");
  await input.fill("Send 0.01 ETH to bob.eth for rent");
  await page.getByRole("button", { name: "Select recipient" }).click();
  const picker = page.getByRole("dialog", { name: "Choose recipient" });
  await expect(picker.locator(".pi").first()).toBeVisible();
  await picker.locator(".pi").first().click();
  await expect(input).toHaveValue(/^Send 0.01 ETH to 0x[0-9a-fA-F]{40} for rent$/);
  await expect(page.getByRole("button", { name: "Select recipient" }).locator(".cav")).toBeVisible();
  await expect(page.locator("#composer-destination")).toHaveClass("visually-hidden");
  await page.locator(".m-a .macts [data-ma=copy]").first().click();
  await expect.poll(() => page.evaluate(() => (window as unknown as { copiedReply?: string }).copiedReply)).toContain("Sepolia");
});

test("payment drawer fits desktop and narrow windows with a receipt timeline", async ({ page }) => {
  await gotoApp(page, "transfer-effects", { sinkLock: true });
  await page.locator('[data-chat="conv_gas"]').click();
  await page.locator(".txmini").click();
  await expect(page.locator(".payment-timeline")).toBeVisible();
  for (const size of [{ width: 1440, height: 900 }, { width: 458, height: 760 }, { width: 375, height: 600 }]) {
    await page.setViewportSize(size);
    await page.waitForTimeout(700);
    await page.screenshot({ path: `/private/tmp/verity-chat-${size.width}.png` });
    const pane = await page.locator("#xpane").boundingBox();
    expect(pane!.y + pane!.height).toBeLessThanOrEqual(size.height);
    expect(await page.locator(".xp-b").evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
    await page.locator(".payment-timeline").scrollIntoViewIfNeeded();
    await expect(page.locator(".payment-timeline")).toBeInViewport();
  }
});

test("your messages allow native text selection without a Copy button", async ({ page }) => {
  await gotoApp(page, "ready", { sinkLock: true });
  await page.locator('[data-chat="conv_gas"]').click();
  const original = "Send 0.01 ETH to 0x61B8ab8b0Bbc20D45519b78D7FA3B723dDdF57A9\nfor rent, please.";
  await page.evaluate(async (text) => {
    const { store } = await import("/src/state/app.ts");
    store.set((s) => ({ messages: { ...s.messages, conv_gas: [...(s.messages.conv_gas ?? []), { id: 912345, conversationId: "conv_gas", seq: 999, role: "user", turnId: "copy-user-turn", text, status: "complete", createdAtMs: Date.now(), updatedAtMs: Date.now() }] } }));
  }, original);
  const bubble = page.locator('.m-u[data-mid="912345"]');
  await expect(bubble.locator(".achip")).toHaveCount(1);
  expect(await bubble.locator(".user-text").evaluate((el) => getComputedStyle(el).userSelect)).toBe("text");
  await expect(bubble.getByRole("button", { name: "Copy", exact: true })).toHaveCount(0);
  await bubble.locator(".user-text").click({ clickCount: 3 });
  await expect.poll(() => page.evaluate(() => window.getSelection()?.toString().trim())).not.toBe("");
  await expect(bubble.getByRole("button", { name: "Retry", exact: true })).toHaveCount(0);
});

// The recipient chip takes only the recipient after "to": a saved contact's name, or one token,
// never the rest of the sentence.
test("the recipient chip names only the recipient, not the rest of the sentence", async ({ page }) => {
  await gotoApp(page, "contacts");
  await page.locator('[data-chat="conv_gas"]').click();
  const input = page.getByRole("textbox", { name: "Message", exact: true });
  await input.fill("Pay 10 USDC to Alice everyday upto 7 days");
  const chip = page.getByRole("button", { name: "Select recipient" });
  await expect(chip).toContainText("Alice");
  await expect(chip).not.toContainText("days");
});
