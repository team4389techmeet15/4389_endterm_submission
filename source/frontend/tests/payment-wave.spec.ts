import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

test("holding reveals the wallet handoff through the reference WebGL lens", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 });
  await gotoApp(page, "payment", { sinkLock: true, params: { dialogs: "accept", opms: "300" } });
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  const hold = page.getByRole("button", { name: "Continue to wallet", exact: true });
  await expect(hold).toBeEnabled();
  await hold.press("Space", { delay: 200 });
  await expect(page.locator(".pw-root")).toHaveCount(0);
  await hold.press("Space", { delay: 1100 });
  const wave = page.locator(".pw-root");
  await expect(wave).toHaveAttribute("data-wave-renderer", "webgl");
  await expect(wave.locator("canvas[data-dw-skip]")).toHaveCount(1);
  await expect(wave.locator(".pay-bubble")).toHaveCount(0);
  await expect(wave.locator(".pw-a")).toHaveText("0.01 ETH");
  await expect(wave.locator(".pw-n")).toHaveText("Continue in your wallet");
  await page.waitForTimeout(400);
  await page.screenshot({ path: "/private/tmp/verity-reference-wave-start.png" });
  await page.waitForTimeout(600);
  await page.screenshot({ path: "/private/tmp/verity-reference-wave-lens.png" });
  await expect(wave).toHaveCount(0, { timeout: 7500 });
  expect(await page.evaluate(() => (window as unknown as { __mockCalls: string[] }).__mockCalls.filter((method) => method === "ApprovePayment"))).toHaveLength(1);
});

test("reduced motion skips the lens while preserving wallet confirmation", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await gotoApp(page, "payment", { sinkLock: true, params: { dialogs: "accept", opms: "300" } });
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  const hold = page.getByRole("button", { name: "Continue to wallet", exact: true });
  await expect(hold).toBeEnabled();
  await hold.press("Space", { delay: 1100 });
  await expect(page.locator(".pw-root")).toHaveCount(0);
  await expect(page.getByRole("region", { name: "Payment progress" })).toBeVisible();
});
