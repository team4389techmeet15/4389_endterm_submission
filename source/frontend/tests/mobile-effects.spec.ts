import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 3 });

async function review(page: Page): Promise<void> {
  await gotoApp(page, "ready", { params: { shortcuts: "1", tag: "1", dialogs: "accept", opms: "300" } });
  await expect(page.locator(".mobile-boot")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Continue to wallet", exact: true })).toBeEnabled();
}

async function approvals(page: Page): Promise<number> {
  return page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls.filter((c) => c === "ApprovePayment").length);
}

test("startup keeps the high-resolution logo sharp throughout its entrance", async ({ page }) => {
  await gotoApp(page, "ready", { params: { latency: "600" } });
  const logo = page.locator(".mobile-boot-logo");
  const image = logo.locator("img");
  await expect(image).toBeVisible();
  await expect(logo).toHaveCSS("filter", "none");
  expect(await image.evaluate((img: HTMLImageElement) => img.naturalWidth >= img.clientWidth * devicePixelRatio)).toBe(true);
  await page.screenshot({ path: "/private/tmp/verity-mobile-sharp-startup.png" });
  await expect(page.locator(".mobile-boot")).toHaveCount(0, { timeout: 12000 });
  await expect(page.locator(".app")).toBeVisible();
});

test("mobile uses the compact desktop review card and hold control", async ({ page }) => {
  await review(page);
  await expect(page.locator(".review-transfer .amt>.ethi")).toBeVisible();
  await expect(page.locator(".review-transfer .amt")).toHaveCSS("display", "flex");
  await expect(page.locator(".review-transfer .rc-f")).toHaveCSS("position", "static");
  await expect(page.locator(".payment-slide,.payment-recipient")).toHaveCount(0);
  await expect(page.locator(".review-transfer")).toContainText("0.00005 ETH");
  await page.screenshot({ path: "/private/tmp/verity-mobile-desktop-review.png" });
  const hold = page.getByRole("button", { name: "Continue to wallet", exact: true });
  await hold.click();
  await hold.press("Space", { delay: 200 });
  expect(await approvals(page)).toBe(0);
  await hold.press("Space", { delay: 1100 });
  await expect.poll(() => approvals(page)).toBe(1);
});

test("reduced motion preserves hold confirmation without a wave", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await review(page);
  await page.getByRole("button", { name: "Continue to wallet", exact: true }).press("Space", { delay: 1100 });
  await expect.poll(() => approvals(page)).toBe(1);
  await expect(page.locator(".pw-root")).toHaveCount(0);
});
