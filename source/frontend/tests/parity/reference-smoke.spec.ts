import { expect, test } from "@playwright/test";
import { freeze, openReference, referenceDir, shot } from "./harness";

test.skip(!referenceDir(), "VERITY_REFERENCE_DIR is not set");

test("reference auth screen renders deterministically", async ({ page }) => {
  await openReference(page, { view: "auth", theme: "dark" });
  await expect(page.locator("#auth")).toBeVisible();
  const family = await page.evaluate(() => getComputedStyle(document.body).fontFamily);
  expect(family).toContain("Archivo");
  await freeze(page);
  const first = await shot(page);
  await page.waitForTimeout(500);
  const second = await shot(page);
  expect(second.equals(first)).toBe(true);
});
