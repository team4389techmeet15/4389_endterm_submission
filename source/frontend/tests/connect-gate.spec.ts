import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

// The connect gate (spec 5.9): the shell opens only with a browser wallet connected.
// opms sets how long the mock's browser page takes to answer a wallet request.
const ROW = '#chatList .chat-i[data-chat="conv_6963"]';

function mockCalls(page: Page, method: string): Promise<number> {
  return page.evaluate((m) => ((window as unknown as { __mockCalls?: string[] }).__mockCalls ?? []).filter((x) => x === m).length, method);
}

function connectButton(page: Page) {
  return page.locator("#acard").getByRole("button", { name: "Connect wallet", exact: true });
}

test("a disconnected wallet shows the connect card and no shell", async ({ page }) => {
  await gotoApp(page, "verity-disconnected");
  await expect(page.locator("#auth")).toBeVisible();
  await expect(connectButton(page)).toBeVisible();
  await expect(page.locator("#side")).toHaveCount(0);
  await expect(page.locator("#acard input")).toHaveCount(0);
});

test("connecting opens the shell, or the setup steps on a first run", async ({ page }) => {
  await gotoApp(page, "verity-disconnected", { params: { opms: "400" } });
  await connectButton(page).click();
  await expect(page.locator("#aBtn")).toHaveClass(/busy/);
  await expect(page.locator("#side")).toBeVisible();
  await expect(page.locator("#auth")).toHaveCount(0);
  expect(await mockCalls(page, "ConnectWallet")).toBe(1);

  await gotoApp(page, "first-run", { params: { wallet: "none", opms: "400", dialogs: "accept" } });
  await connectButton(page).click();
  await expect(page.getByRole("heading", { name: "Choose your assistant" })).toBeVisible();
  await expect(page.locator("#side")).toHaveCount(0);
});

test("a failed connection shakes the card and says why", async ({ page }) => {
  // The wallet-declined scenario's browser page declines every request.
  await gotoApp(page, "wallet-declined", { params: { wallet: "none", opms: "300" } });
  await connectButton(page).click();
  await expect(page.locator("#acard")).toHaveClass(/shake/);
  await expect(page.locator("#acard").getByRole("alert")).toContainText("MetaMask declined the connection");
  await expect(page.locator("#side")).toHaveCount(0);
});

test("the browser choice opens in a popover and saves the pick", async ({ page }) => {
  await gotoApp(page, "verity-disconnected");
  await page.locator(".cn-browser-options summary").click();
  await page.locator("#acard").getByRole("button", { name: /^Browser/ }).click();
  const pop = page.locator("#pop");
  await expect(pop).toBeVisible();
  await pop.getByRole("menuitemradio", { name: /Safari/ }).click();
  await expect.poll(() => mockCalls(page, "SetWalletBrowser")).toBe(1);
});

test("Sign out in Settings forgets the wallet and returns to the card", async ({ page }) => {
  await gotoApp(page, "ready");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: "Settings", exact: true }).click();
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(connectButton(page)).toBeVisible();
  await expect(page.locator("#side")).toHaveCount(0);
  expect(await mockCalls(page, "ForgetWallet")).toBe(1);
});

// Review Focus 2: a wallet that drops mid-session closes the shell; reconnecting restores the open chat.
test("a dropped wallet returns to the card and reconnecting restores the conversation", async ({ page }) => {
  await page.clock.install();
  await gotoApp(page, "ready", { params: { walletDropMs: "60000", opms: "300" } });
  await page.locator(ROW).click();
  await expect(page.locator(ROW)).toHaveAttribute("aria-current", "page");
  await page.clock.runFor(60_000);
  await expect(connectButton(page)).toBeVisible();
  await expect(page.locator("#side")).toHaveCount(0);

  await connectButton(page).click();
  // The check (520 ms), the card leaving over the app (380 ms), then the .6 s fade of #auth.
  await page.clock.runFor(300 + 520 + 380 + 600 + 500);
  await expect(page.locator(ROW)).toHaveAttribute("aria-current", "page");
  await expect(page.locator("#auth")).toHaveCount(0);
});

test("a request that ends without an answer shakes the card and says so", async ({ page }) => {
  await gotoApp(page, "verity-disconnected", { params: { opms: "400", opEnd: "silent" } });
  await connectButton(page).click();
  await expect(page.locator("#acard")).toHaveClass(/shake/);
  await expect(page.locator("#acard").getByRole("alert")).toHaveText("The wallet request ended without a result");
  await expect(page.locator("#side")).toHaveCount(0);
});

test("a failure already shown at mount does not shake the card", async ({ page }) => {
  await gotoApp(page, "bridge-unavailable");
  await expect(page.locator("#acard").getByRole("alert")).toContainText("in use by another process");
  await expect(page.locator("#acard")).not.toHaveClass(/shake/);
});

// One wallet row holds either the connected wallet or a watched address (spec 5.9).
test("the Wallet screen has no watch-only form, and a watched address closes the shell", async ({ page }) => {
  await page.clock.install();
  await gotoApp(page, "ready", { params: { walletDropMs: "60000", walletDropTo: "watch" } });
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  await expect(page.getByRole("heading", { name: "Wallet", level: 1 })).toBeVisible();
  await expect(page.getByRole("heading", { name: "Watch an address" })).toHaveCount(0);
  await expect(page.getByRole("textbox", { name: "Ethereum address" })).toHaveCount(0);
  await page.clock.runFor(60_000);
  await expect(connectButton(page)).toBeVisible();
  await expect(page.locator("#side")).toHaveCount(0);
});

test("the reference connect screen can skip into chat without wallet authorization", async ({ page }) => {
  await page.setViewportSize({ width: 1180, height: 900 });
  await gotoApp(page, "verity-disconnected", { sinkLock: true });
  await expect(page.locator("#aSub")).toContainText("Verity never holds your keys");
  await expect(page.locator(".alogo .metallic-logo")).toHaveClass(/ready/);
  await expect(page.locator(".alogo .metallic-logo svg")).toHaveAttribute("viewBox", "0 7 199 127");
  await page.locator("#acard").evaluate(async (el) => { await Promise.all(el.getAnimations().map((animation) => animation.finished)); });
  await page.screenshot({ path: "/private/tmp/verity-connect-reference.png" });
  await page.getByRole("button", { name: /Skip for now/ }).click();
  await expect(page.locator("#side")).toBeVisible();
  await page.evaluate(async () => { const { refreshWallet } = await import("/src/state/app.ts"); await refreshWallet(); });
  await expect(page.locator("#side")).toBeVisible();
  expect(await mockCalls(page, "ConnectWallet")).toBe(0);
  expect(await mockCalls(page, "ApprovePayment")).toBe(0);
  await expect(page.locator(".brand .metallic-logo")).toHaveClass(/ready/);
});

test("skipping without a model opens setup and the small connect window scrolls", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 600 });
  await gotoApp(page, "first-run", { params: { wallet: "none" }, sinkLock: true });
  const skip = page.getByRole("button", { name: /Skip for now/ });
  await skip.scrollIntoViewIfNeeded();
  await expect(skip).toBeInViewport();
  expect(await page.locator("#auth").evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
  await skip.click();
  await expect(page.getByRole("heading", { name: "Choose your assistant" })).toBeVisible();
  expect(await mockCalls(page, "ConnectWallet")).toBe(0);
});
