import { expect, test } from "@playwright/test";

// The mock "grants" scenario (src/dev/mockBackend.ts) lists one USDC grant in each state on Sepolia.
test("each grant shows its state, and Revoke calls the API once", async ({ page }) => {
  // The mock logs each RevokeGrant call. Like Go, it lets a second call through while the
  // first dialog is open, so only the page can keep a double click to one call.
  const revokeCalls: string[] = [];
  page.on("console", (msg) => {
    const m = /^\[mock\] RevokeGrant (\S+)$/.exec(msg.text());
    if (m) revokeCalls.push(m[1] ?? "");
  });
  await page.goto("/?state=grants&shots=1&dialogs=accept");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const list = page.getByRole("region", { name: "Grants" }).getByRole("listitem");
  await expect(list).toHaveCount(6);
  await expect(page.locator('[data-g="grant_active"]')).toContainText("Active");
  await expect(page.locator('[data-g="grant_pending"]')).toContainText("Revoke pending");
  await expect(page.locator('[data-g="grant_revoked"]')).toContainText("Revoked");
  await expect(page.locator('[data-g="grant_expired"]')).toContainText("Expired");
  await expect(page.locator('[data-g="grant_owner"]')).toContainText("Smart account not active");

  // A revoked grant and a pending revoke offer no Revoke button.
  await expect(page.locator('[data-g="grant_pending"]').getByRole("button", { name: "Revoke" })).toHaveCount(0);
  await expect(page.locator('[data-g="grant_revoked"]').getByRole("button", { name: "Revoke" })).toHaveCount(0);

  const revoke = page.locator('[data-g="grant_active"]').getByRole("button", { name: "Revoke" });
  await revoke.dblclick();
  await expect(page.locator('[data-g="grant_active"]')).toContainText("Revoke pending");
  await expect(page.locator('[data-g="grant_active"]').getByRole("button", { name: "Revoke" })).toHaveCount(0);
  await expect(page.getByText("Compare the matching code")).toBeVisible();
  expect(revokeCalls).toEqual(["grant_active"]);
});

test("an x402 budget has a Revoke action without a recipient", async ({ page }) => {
  await page.goto("/?state=grants&shots=1&dialogs=accept");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const budget = page.getByRole("region", { name: "Grants" }).getByRole("listitem").filter({ hasText: "x402 budget" });
  await budget.getByRole("button", { name: "Revoke" }).click();
  await expect(budget).toContainText("Revoke pending");
  await expect(budget.getByRole("button", { name: "Revoke" })).toHaveCount(0);
});

// ?revokeOutcome makes the mock wallet answer the revoke after opms, and the mock posts
// call.status_updated as Go's call tracker does. A revert reaches the page with no wallet answer.
test("a grant revoke that reverts shows the grant active again and says why", async ({ page }) => {
  await page.goto("/?state=grants&shots=1&dialogs=accept&opms=1000&revokeOutcome=reverted");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const grants = page.getByRole("region", { name: "Grants" });
  const first = grants.locator('[data-g="grant_active"]');
  await first.getByRole("button", { name: "Revoke" }).click();
  await expect(first).toContainText("Revoke pending");
  await expect(grants.getByText("The revoke failed on chain. The grant can still pay.")).toBeVisible();
  await expect(first).toContainText("Active");
  await expect(first.getByRole("button", { name: "Revoke" })).toBeVisible();
});

test("a grant revoke that lands shows the grant revoked", async ({ page }) => {
  await page.goto("/?state=grants&shots=1&dialogs=accept&opms=1000&revokeOutcome=landed");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const grants = page.getByRole("region", { name: "Grants" });
  const first = grants.locator('[data-g="grant_active"]');
  await first.getByRole("button", { name: "Revoke" }).click();
  await expect(grants.getByText("The grant revoke is on chain.")).toBeVisible();
  await expect(first).toContainText("Revoked");
  await expect(first.getByRole("button", { name: "Revoke" })).toHaveCount(0);
});

// The grant list's chain read has a record of its own, and a revoke shows the record of
// its call action.
test("the grant check and a grant revoke each show their record", async ({ page }) => {
  await page.goto("/?state=grants&shots=1&dialogs=accept");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const region = page.getByRole("region", { name: "Grants" });
  await region.getByRole("button", { name: "Record of the grant check" }).click();
  await expect(region.getByText("Reached outside parties")).toBeVisible();
  const list = region.getByRole("listitem");
  await page.locator('[data-g="grant_active"]').getByRole("button", { name: "Revoke" }).click();
  await expect(page.locator('[data-g="grant_active"]')).toContainText("Revoke pending");
  await page.locator('[data-g="grant_active"]').getByRole("button", { name: "Record of the call" }).click();
  await expect(page.locator('[data-g="grant_active"]').getByText("Reached outside parties")).toBeVisible();
});

test("every grant has a spending bar, with honest unavailable and period states", async ({ page }) => {
  await page.setViewportSize({ width: 1652, height: 1080 });
  await page.goto("/?state=grants&shots=1&sinklock=1");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants", exact: true }).click();
  const cards = page.locator("#glist > .gcard");
  await expect(cards).toHaveCount(6);
  await expect(page.locator("#glist .gprog")).toHaveCount(6);
  const active = page.locator('[data-g="grant_active"]');
  await expect(active.getByRole("progressbar", { name: "Grant spending", exact: true })).toHaveAttribute("aria-valuenow", "25");
  await expect(active).toContainText("25% used");
  await expect(active).toContainText("18.75 USDC left");
  await expect(page.locator('[data-g="grant_x402"]')).toContainText("40% used this period");
  await expect(page.locator('[data-g="grant_expired"] .gprog')).toHaveAttribute("aria-valuenow", "25");
  const unavailable = page.locator('[data-g="grant_owner"]');
  await expect(unavailable).toContainText("Usage unavailable");
  await expect(unavailable.locator(".gprog")).not.toHaveAttribute("aria-valuenow");
  await page.locator("#gYour").scrollIntoViewIfNeeded();
  await page.waitForTimeout(1100);
  const bars = await Promise.all([0, 1, 2].map((index) => cards.nth(index).locator(".gprog").boundingBox()));
  const positions = bars.map((box) => box!.y);
  expect(Math.max(...positions) - Math.min(...positions)).toBeLessThan(1);
  await page.screenshot({ path: "/tmp/verity-grant-spending-bars.png" });
});

test("a returned grant request offers verification without a Record button", async ({ page }) => {
  await page.goto("/?state=grants&shots=1&sinklock=1&pendingGrant=returned");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants", exact: true }).click();
  const request = page.locator(".prop", { hasText: "The wallet answered. Verify it to save the grant." });
  await expect(request.getByText("The wallet answered. Verify it to save the grant.")).toBeVisible();
  await expect(request.getByRole("button", { name: "Record", exact: true })).toHaveCount(0);
  await request.getByRole("button", { name: "Verify wallet grant", exact: true }).click();
  await expect(page.getByText("Grant verified and saved.", { exact: true })).toBeVisible();
  await expect(request).toHaveCount(0);
});
