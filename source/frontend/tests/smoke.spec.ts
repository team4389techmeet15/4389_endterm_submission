import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

test("settings page loads with the mock backend", async ({ page }) => {
  await gotoApp(page, "default");
  await page.getByRole("button", { name: "Settings", exact: true }).click();
  await expect(page.getByRole("heading", { name: "Settings", level: 1 })).toBeVisible();
});
