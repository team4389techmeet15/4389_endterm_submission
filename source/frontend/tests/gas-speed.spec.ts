import { expect, test } from "@playwright/test";
import { gotoApp } from "./helpers";

// Each preset shows its fee at the review block (mockBackend: 21,000 gas, base fee 1 gwei, tip 0.1 gwei, maximum 2 gwei).
const labels = { low: "Slow", mid: "Normal", high: "Fast" };
const fee = { low: "≈ 0.0000221 ETH", mid: "≈ 0.0000231 ETH", high: "≈ 0.0000252 ETH" };

for (const speed of ["low", "mid", "high"] as const) {
  test(`${speed} gas speed is sent with this payment approval`, async ({ page }) => {
    await gotoApp(page, "payment", { params: { dialogs: "accept", opms: "300" } });
    await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
    const presets = page.getByRole("group", { name: "Gas speed" });
    await expect(presets.getByRole("button", { name: "Normal", exact: true })).toHaveAttribute("aria-pressed", "true");
    await presets.getByRole("button", { name: labels[speed] }).click();
    await expect(presets.getByRole("button", { name: labels[speed] })).toHaveAttribute("aria-pressed", "true");
    await expect(presets.getByRole("button", { name: labels[speed] })).toHaveAttribute("title", fee[speed]);
    await expect(page.locator(".review-transfer .rc-row", { hasText: "Network fee" })).toContainText(fee[speed]);
    await page.evaluate(async () => {
      const { desktopAPI } = await import("/src/bridge/api.ts");
      const approve = desktopAPI.approvePayment.bind(desktopAPI);
      desktopAPI.approvePayment = (req) => {
        (window as unknown as { __gasApproval: unknown }).__gasApproval = req;
        return approve(req);
      };
    });
    await page.getByRole("button", { name: "Continue to wallet", exact: true }).press("Space", { delay: 1100 });
    await expect.poll(() => page.evaluate(() => (window as unknown as { __gasApproval?: { gasSpeed: string } }).__gasApproval?.gasSpeed)).toBe(speed);
    await expect(page.getByRole("region", { name: "Payment progress" })).toBeVisible();
  });
}
