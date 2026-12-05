import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

test("a finished reply offers its Record, and the stored trace is kept", async ({ page }) => {
  await gotoApp(page, "ready");
  await page.getByRole("button", { name: /Gas on Sepolia and Anvil/ }).click();
  const log = page.getByRole("log", { name: "Messages" });
  await expect(log.locator(".macts [data-ma=copy]")).toBeVisible();
  const record = log.locator(".msg-record").first().getByRole("button", { name: "Record", exact: true });
  await expect(record).toBeVisible();
  await record.click();
  // A turn's record has a Trace tab next to its Record.
  const opened = log.locator(".msg-record").first();
  await expect(opened.getByRole("button", { name: "Hide record", exact: true })).toBeVisible();
  await expect(opened.getByRole("tab", { name: "Trace" })).toBeVisible();
  const trace = await page.evaluate(async () => {
    const { desktopAPI } = await import("/src/bridge/api.ts");
    return desktopAPI.getTurnTrace({ turnId: "turn_conv_gas_1" });
  });
  expect(trace).toBeTruthy();
});

test("a record that is not a turn shows no tabs", async ({ page }) => {
  await page.goto("/?state=allowances&shots=1");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const safety = page.getByRole("region", { name: "Account safety" });
  await safety.getByRole("button", { name: "Record", exact: true }).click();
  await expect(safety.getByText("Reached outside parties")).toBeVisible();
  await expect(safety.getByRole("tablist")).toHaveCount(0);
  await expect(safety.getByRole("tabpanel")).toHaveCount(0);
});
