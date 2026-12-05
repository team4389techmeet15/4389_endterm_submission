import { expect, test } from "@playwright/test";
import { gotoApp, openSettings } from "./helpers";

// The iOS app shows this same Verity app (npm run build:mobile); on a phone-sized screen the
// sidebar folds behind the menu button and every desktop view stays reachable.
test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });

test("a phone-sized screen reaches the desktop views through the menu", async ({ page }) => {
  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(error.message));
  await gotoApp(page, "ready");
  await expect(page.locator("#hamb")).toBeVisible();
  await page.locator("#hamb").click();
  await openSettings(page);
  const wideCards = await page.evaluate(() => [...document.querySelectorAll(".view .scard")].filter((card) => card.getBoundingClientRect().right > window.innerWidth).length);
  expect(wideCards).toBe(0);
  await page.locator("#hamb").click();
  // The account row at the foot of the menu opens the Wallet page; its name holds the address.
  await page.locator("#side").getByRole("button", { name: /^Wallet: / }).click();
  await expect(page.getByRole("heading", { name: "Wallet", level: 1 })).toBeVisible();
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
  expect(overflow).toBeLessThanOrEqual(0);
  expect(errors).toEqual([]);
});


test("phone header keeps model, reasoning, and network controls available", async ({ page }) => {
  await gotoApp(page, "ready");
  await page.getByRole("button", { name: "Model and network", exact: true }).click();
  await expect(page.getByRole("slider", { name: "Reasoning effort" })).toBeVisible();
  await page.getByRole("button", { name: "Thorough", exact: true }).click();
  await expect(page.locator("#modelTx")).toContainText("Thorough");
  await page.getByRole("button", { name: "Manage models", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Settings", level: 1 })).toBeVisible();
  await page.getByRole("button", { name: "Back to chat", exact: true }).click();
  await expect(page.getByRole("textbox", { name: "Message", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Attach document", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Commands", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Start voice input", exact: true })).toBeVisible();
});

test("phone drawer dismisses, switches themes, and keeps every section reachable", async ({ page }) => {
  await gotoApp(page, "ready");
  await page.locator("#hamb").click();
  await expect(page.locator("#hamb")).toHaveAttribute("aria-expanded", "true");
  await page.getByRole("button", { name: "Close menu", exact: true }).click({ position: { x: 380, y: 400 } });
  await expect(page.locator("#hamb")).toHaveAttribute("aria-expanded", "false");
  await page.locator("#hamb").click();
  const theme = await page.locator("html").getAttribute("data-theme");
  await page.locator("#side #themeBtn").click();
  await expect(page.locator("html")).toHaveAttribute("data-theme", theme === "dark" ? "light" : "dark");
  await page.keyboard.press("Escape");
  await expect(page.locator("#hamb")).toBeFocused();
  // The menu opens each section; the account row opens Wallet and its gear opens Settings.
  for (const name of ["Overview", "Grants", "Contacts", /^Wallet: /, "Settings"]) {
    await page.locator("#hamb").click();
    await page.locator("#side").getByRole("button", typeof name === "string" ? { name, exact: true } : { name }).click();
    await expect(page.getByRole("button", { name: "Back to chat", exact: true })).toBeVisible();
    await expect(page.locator("#hamb")).toHaveAttribute("aria-expanded", "false");
    await page.getByRole("button", { name: "Back to chat", exact: true }).click();
    await expect(page.locator("#ta")).toBeVisible();
  }
  // Help sits in the header, next to the menu button.
  await page.locator("#helpBtn").click();
  await expect(page.getByRole("heading", { name: "Help", level: 1 })).toBeVisible();
  await page.getByRole("button", { name: "Back to chat", exact: true }).click();
  await expect(page.locator("#ta")).toBeVisible();
  const calls = await page.evaluate(() => (window as unknown as { __mockCalls?: string[] }).__mockCalls ?? []);
  expect(calls.filter((call) => ["ApprovePayment", "PreparePayment", "ConnectWallet", "SendChat"].includes(call))).toEqual([]);
});

test("phone composer and payment sheet stay within safe areas on small screens", async ({ page }) => {
  for (const width of [320, 390, 430]) {
    await page.setViewportSize({ width, height: 844 });
    await gotoApp(page, "ready");
    await page.locator("#ta").waitFor();
    await page.addStyleTag({ content: ":root{--mobile-top:47px;--mobile-bottom:34px}" });
    const header = await page.locator(".main>.top").boundingBox();
    expect(header!.height).toBeGreaterThanOrEqual(107);
    const send = await page.getByRole("button", { name: "Send", exact: true }).boundingBox();
    expect(send!.x).toBeGreaterThanOrEqual(0);
    expect(send!.x + send!.width).toBeLessThanOrEqual(width);
    expect(send!.y + send!.height).toBeLessThanOrEqual(810);
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  }
  await gotoApp(page, "transfer-effects");
  await page.addStyleTag({ content: ":root{--mobile-top:47px;--mobile-bottom:34px}" });
  await page.locator("#hamb").click();
  await page.locator('[data-chat="conv_gas"]').click();
  await page.locator(".txmini").first().click();
  await expect(page.locator(".payment-timeline")).toBeVisible();
  const sheet = await page.locator("#xpane").boundingBox();
  expect(sheet!.y).toBeGreaterThanOrEqual(47);
  expect(sheet!.y + sheet!.height).toBeLessThanOrEqual(844);
  await expect.poll(() => page.locator(".xp-b").evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
});

test("phone controls fit the keyboard viewport and landscape orientation", async ({ page }) => {
  await page.addInitScript(() => {
    const viewport = Object.assign(new EventTarget(), { height: 844 });
    Object.defineProperty(window, "visualViewport", { configurable: true, value: viewport });
  });
  await gotoApp(page, "balance");
  await expect(page.locator("#modelTx")).toContainText("Sepolia");
  await page.evaluate(() => {
    const viewport = window.visualViewport as unknown as EventTarget & { height: number };
    viewport.height = 420;
    viewport.dispatchEvent(new Event("resize"));
  });
  await expect.poll(async () => {
    const send = await page.getByRole("button", { name: "Send", exact: true }).boundingBox();
    return send!.y + send!.height;
  }).toBeLessThanOrEqual(420);
  await page.setViewportSize({ width: 844, height: 390 });
  await page.evaluate(() => {
    const viewport = window.visualViewport as unknown as EventTarget & { height: number };
    viewport.height = 390;
    viewport.dispatchEvent(new Event("resize"));
  });
  await expect(page.getByRole("button", { name: "Model and network", exact: true })).toBeVisible();
  await expect(page.locator("#ta")).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
});
