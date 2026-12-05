import { expect, test } from "@playwright/test";
import { advance, freeze, openReference, referenceDir, shot } from "./harness";

test.skip(!referenceDir(), "VERITY_REFERENCE_DIR is not set");

test("advance pins a view transition at fixed points", async ({ page }) => {
  test.setTimeout(60_000);
  await openReference(page, { view: "agent", theme: "dark" });
  await freeze(page);
  await page.locator('.ni[data-view="overview"]').click();
  const at = async (ms: number) => {
    await advance(page, ms);
    return shot(page, { animations: "allow" });
  };
  const start = await at(0);
  const mid = await at(120);
  const end = await at(400);
  expect(start.equals(end)).toBe(false);
  expect((await shot(page, { animations: "allow" })).equals(end)).toBe(true);
  expect(mid.equals(start) && mid.equals(end)).toBe(false);
});
