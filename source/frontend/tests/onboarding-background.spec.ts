import { expect, test, type Page } from "@playwright/test";
import { gotoApp } from "./helpers";

// Reports whether the background has painted a visible trail.
function hasGlow(page: Page): Promise<boolean> {
  return page.locator("#authGlow").evaluate((canvas: HTMLCanvasElement) => {
    const ctx = canvas.getContext("2d");
    return !!ctx && ctx.getImageData(0, 0, canvas.width, canvas.height).data.some((value, i) => i % 4 === 3 && value > 0);
  });
}

test("desktop connect uses the animated reference without blocking wallet connection", async ({ page }) => {
  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(error.message));
  await gotoApp(page, "verity-disconnected", { sinkLock: true, params: { opms: "300" } });
  await expect(page.locator("#authBg > g:last-child path[data-ring]")).toHaveCount(6);
  await expect(page.locator("#authBg > g:last-child line")).toHaveCount(2);
  await expect(page.locator("#authGlow")).toHaveCSS("pointer-events", "none");
  await expect.poll(() => hasGlow(page)).toBe(true);
  await page.screenshot({ path: "/private/tmp/verity-desktop-onboarding-background.png" });
  await page.getByRole("button", { name: "Connect wallet", exact: true }).click();
  await expect(page.locator("#side")).toBeVisible();
  await expect(page.locator("#authGlow")).toHaveCount(0);
  expect(errors).toEqual([]);
});

test("desktop setup retains the reference background in light mode and on resize", async ({ page }) => {
  await gotoApp(page, "first-run", { params: { wallet: "none", theme: "light" } });
  await page.getByRole("button", { name: "Skip for now", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Choose your assistant" })).toBeVisible();
  await expect(page.locator("html")).toHaveAttribute("data-theme", "light");
  await expect.poll(() => hasGlow(page)).toBe(true);
  await page.setViewportSize({ width: 1100, height: 760 });
  await expect(page.locator("#authBg")).toHaveAttribute("viewBox", "0 0 1100 760");
  await expect(page.locator("#authBg .halo path").first()).toHaveCSS("stroke", "rgba(22, 104, 255, 0.06)");
  await page.screenshot({ path: "/private/tmp/verity-desktop-setup-background.png" });
});

test("reduced motion keeps the diamonds static and resumes trails when enabled", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await gotoApp(page, "verity-disconnected");
  await expect(page.locator("#authBg > g:last-child path[data-ring]")).toHaveCount(6);
  expect(await hasGlow(page)).toBe(false);
  await page.emulateMedia({ reducedMotion: "no-preference" });
  await expect.poll(() => hasGlow(page)).toBe(true);
  await page.emulateMedia({ reducedMotion: "reduce" });
  await expect.poll(() => hasGlow(page)).toBe(false);
});

test("canvas unavailability leaves the static background and connection usable", async ({ page }) => {
  await page.addInitScript(() => { HTMLCanvasElement.prototype.getContext = () => null; });
  await gotoApp(page, "verity-disconnected", { params: { opms: "300" } });
  await expect(page.locator("#authBg > g:last-child path[data-ring]")).toHaveCount(6);
  await page.getByRole("button", { name: "Connect wallet", exact: true }).click();
  await expect(page.locator("#side")).toBeVisible();
});
