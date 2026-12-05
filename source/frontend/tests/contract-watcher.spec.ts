import { expect, test, type Page } from "@playwright/test";

// Contract watcher (DA-99) on the mock "watcher-alerts" scenario (src/dev/mockBackend.ts):
// a critical alert that holds Uniswap, a warning, and an info alert that does not raise the
// badge. The tests run in dev mode, so src/dev/mockBackend.ts answers every request.

async function openActivity(page: Page) {
  await page.goto("/?state=watcher-alerts&shots=1&dialogs=accept");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const panel = page.getByRole("region", { name: "Blocked by a contract change", exact: true });
  await expect(panel).toBeVisible();
  return panel;
}

test("the Wallet shows only the alerts that hold a venue", async ({ page }) => {
  const panel = await openActivity(page);
  await expect(page.getByRole("heading", { name: /^Alerts/ })).toHaveCount(0);
  await expect(page.getByRole("list", { name: "Open alerts" })).toHaveCount(0);
  // The warning and the info alert hold no venue, so they stay out of the page.
  await expect(panel.getByText("Aave V3 account")).toHaveCount(0);
});

test("an alert that holds a venue still shows, so the hold can be lifted", async ({ page }) => {
  const panel = await openActivity(page);
  const banner = panel.getByRole("alert");
  await expect(banner).toHaveCount(1);
  await expect(banner).toContainText("Uniswap");
  await expect(banner).toContainText("blocked until you acknowledge");
});

test("Acknowledge calls AckWatchAlert and the hold leaves the page", async ({ page }) => {
  const panel = await openActivity(page);
  await panel.getByRole("alert").getByRole("button", { name: "Acknowledge" }).click();
  // With no hold left, the section leaves the page.
  await expect(panel).toHaveCount(0);
});

test("a watch.alert notice that holds a venue shows between passes", async ({ page }) => {
  const panel = await openActivity(page);
  await page.evaluate(() => {
    (window as unknown as { __alMockWatch: { addAlert: (alert: unknown) => void } }).__alMockWatch.addAlert({
      id: 9,
      chainId: 11155111,
      kind: "contract_changed",
      severity: "critical",
      subject: "Aave Pool",
      block: 7_412_931,
      message: "A pinned Aave contract changed on chain.",
      holdVenue: "aave",
      createdMs: Date.now(),
    });
    (window as unknown as { __alReceiveNotice?: (notice: unknown) => void }).__alReceiveNotice?.({
      kind: "watch.alert",
      payload: { id: 9 },
    });
  });
  await expect(panel.getByRole("alert")).toHaveCount(2);
  await expect(panel.getByRole("alert").filter({ hasText: "Aave V3" })).toBeVisible();
});

test("an expected payment alert pops up with a button that opens Transactions", async ({ page }) => {
  await page.goto("/?state=watcher-alerts&shots=1&dialogs=accept");
  // Notices reach the page only after the app has started listening.
  await expect(page.getByRole("button", { name: "Settings", exact: true })).toBeVisible();
  await page.evaluate(() => {
    (window as unknown as { __alReceiveNotice?: (notice: unknown) => void }).__alReceiveNotice?.({
      kind: "watch.alert",
      payload: { id: 12, kind: "payment_arrived", severity: "info", message: "The payment you expected arrived: 5 USDC.", chainId: 11155111 },
    });
  });
  const popup = page.locator(".toast").filter({ hasText: "The payment you expected arrived" });
  await expect(popup).toBeVisible();
  await popup.getByRole("button", { name: "View" }).click();
  await expect(page.locator("#txSec")).toBeVisible();
});

test("a triggered order shows the order-ready strip", async ({ page }) => {
  await page.goto("/?state=watcher-alerts&shots=1&dialogs=accept");
  await page.evaluate(() => {
    (window as unknown as { __alReceiveNotice?: (notice: unknown) => void }).__alReceiveNotice?.({ kind: "trade.triggered", payload: { orderId: "ord-1", block: 1 } });
  });
  await expect(page.getByRole("button", { name: "Review fill" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Review fill" })).toHaveCount(1);
});

test("the chat menu fills what the app knows into a command", async ({ page }) => {
  await page.goto("/?state=watcher-alerts&shots=1&dialogs=accept");
  const input = page.locator("#ta");
  await input.fill("/contract-watcher");
  await page.getByRole("button", { name: /Acknowledge alert/ }).click();
  await expect(input).toHaveValue("acknowledge alert 2");
  await input.fill("");
  await input.fill("/morpho");
  await page.getByRole("button", { name: /Set my vault's cap/ }).click();
  await expect(input).toHaveValue("set my Morpho vault my-orion-vault cap on weth-usdc to [amount]");
});

test("a triggered order found after start shows the order-ready strip without a notice", async ({ page }) => {
  await page.goto("/?state=order-triggered&shots=1&dialogs=accept");
  await expect(page.getByRole("button", { name: "Review fill" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Review fill" })).toHaveCount(1);
});

test("a long alert keeps its close button on screen and the button discards it", async ({ page }) => {
  await page.setViewportSize({ width: 420, height: 700 });
  await page.goto("/?state=watcher-alerts&shots=1&dialogs=accept");
  await page.locator("#hamb").click();
  await expect(page.getByRole("button", { name: "Settings", exact: true })).toBeVisible();
  await page.keyboard.press("Escape");
  const message = "A USDC approval to Uniswap V3 position manager (0x1238536071E1c677A632429e3655c799b22cDA52) is still above zero (0.000000000003436382 USDC left) after its action. Only that contract can spend it. You can revoke it in your wallet by approving 0.";
  await page.evaluate((text) => {
    (window as unknown as { __alReceiveNotice?: (notice: unknown) => void }).__alReceiveNotice?.({ kind: "watch.alert", payload: { id: 77, kind: "allowance_left", severity: "warning", message: text } });
  }, message);
  const toast = page.locator(".toast").filter({ hasText: "position manager" });
  const close = toast.getByRole("button", { name: "Dismiss notification" });
  await expect(close).toBeVisible();
  const box = await close.boundingBox();
  expect(box && box.x + box.width).toBeLessThanOrEqual(420);
  await close.click();
  await expect(toast).toHaveCount(0);
});
