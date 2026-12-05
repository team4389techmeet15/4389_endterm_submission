import { expect, test } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });

test("a cold Shortcuts link reaches the matching hold without approving", async ({ page }) => {
  await gotoApp(page, "ready", { params: { shortcuts: "1", tag: "1" } });
  const hold = page.getByRole("button", { name: "Continue to wallet", exact: true });
  await expect(hold).toBeVisible();
  await expect(page.locator("#xpane")).toContainText("0.00005");
  await expect(page.locator("#xpane")).toContainText("Sepolia");
  const calls = await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls);
  expect(calls.filter((c) => c === "SendChat")).toHaveLength(1);
  expect(calls.filter((c) => c === "PreparePayment")).toHaveLength(1);
  expect(calls).not.toContain("ApprovePayment");
  await hold.click();
  expect(await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls.includes("ApprovePayment"))).toBe(false);
});

test("a warm link opens a payment from Settings and duplicate taps do not send twice", async ({ page }) => {
  await gotoApp(page, "ready", { params: { shortcuts: "1" } });
  await page.locator("#hamb").click();
  await openSettings(page);
  await page.evaluate(() => {
    const mock = window as unknown as { __mockOpenPaymentLink: () => void };
    mock.__mockOpenPaymentLink();
    mock.__mockOpenPaymentLink();
  });
  await expect(page.getByRole("button", { name: "Continue to wallet", exact: true })).toBeVisible();
  const calls = await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls);
  expect(calls.filter((c) => c === "SendChat")).toHaveLength(1);
  expect(calls.filter((c) => c === "PreparePayment")).toHaveLength(1);
});

test("the free card button explains how the automation supplies the URL", async ({ page }) => {
  await gotoApp(page, "ready", { params: { shortcuts: "1" } });
  await page.getByRole("button", { name: "Tap card with Shortcuts", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Tap card", exact: true });
  await expect(dialog).toContainText("Tap your registered card");
  await expect(dialog).toContainText("does not read the card’s contents");
  await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(dialog).toHaveCount(0);
});

test("simulation refusal stays visible and never opens approval", async ({ page }) => {
  await gotoApp(page, "payment-sim-off", { params: { shortcuts: "1", tag: "1" } });
  await expect(page.locator("#xpane").getByRole("alert")).toBeVisible();
  await expect(page.getByRole("button", { name: "Continue to wallet", exact: true })).toHaveCount(0);
  expect(await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls.includes("ApprovePayment"))).toBe(false);
});

for (const mismatch of ["network", "amount", "recipient"]) {
  test(`a changed review ${mismatch} stops automatic preparation`, async ({ page }) => {
    await gotoApp(page, "ready", { params: { shortcuts: "1", tag: "1", shortcutMismatch: mismatch } });
    await expect(page.locator("#xpane").getByRole("alert")).toContainText("differs from the card request");
    await expect(page.getByRole("button", { name: "Continue to wallet", exact: true })).toHaveCount(0);
  });
}

test("a turn with no draft leaves the chat available", async ({ page }) => {
  await gotoApp(page, "ready", { params: { shortcuts: "1", tag: "1", noDraft: "1" } });
  await expect(page.getByRole("log", { name: "Messages" })).toContainText("I could not prepare this payment.");
  const calls = await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls);
  expect(calls).not.toContain("PreparePayment");
  expect(calls).not.toContain("ApprovePayment");
});

test("multiple drafts require manual review", async ({ page }) => {
  await gotoApp(page, "ready", { params: { shortcuts: "1", tag: "1", multipleDrafts: "1" } });
  await expect(page.locator("#xpane").getByRole("alert")).toContainText("one matching transfer");
  const calls = await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls);
  expect(calls).not.toContain("PreparePayment");
});

test("expired requests never reach the model", async ({ page }) => {
  await gotoApp(page, "ready", { params: { shortcuts: "1", tag: "1", linkError: "1" } });
  await expect(page.getByText("The card request expired. Tap the card again.", { exact: true })).toBeVisible();
  const calls = await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls);
  expect(calls).not.toContain("SendChat");
});

test("a pending card request waits for wallet connection", async ({ page }) => {
  await gotoApp(page, "ready", { params: { shortcuts: "1", tag: "1", wallet: "none", opms: "200" } });
  const connect = page.locator("#acard").getByRole("button", { name: "Connect wallet", exact: true });
  await expect(connect).toBeVisible();
  const calls = await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls);
  expect(calls).not.toContain("TakePaymentLink");
  expect(calls).not.toContain("SendChat");
  await connect.click();
  await expect(page.getByRole("button", { name: "Continue to wallet", exact: true })).toBeVisible();
});
