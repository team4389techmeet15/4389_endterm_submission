import { expect, test } from "@playwright/test";

// The review card on the mock "payment" scenario (src/dev/mockBackend.ts): one 0.01 ETH call,
// two balance changes and the simulated block.
test("the card lists each call, each balance change with its sign, and the block", async ({ page }) => {
  await page.goto("/?state=payment&shots=1&dialogs=accept");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();

  await page.locator(".review-details > summary").click();
  const calls = page.getByRole("list", { name: "Calls your wallet will sign" });
  await expect(calls.getByRole("listitem")).toHaveText(["Send 0.01 ETH to 0x70997970C51812dc3A010C7d01b50e0d17dc79C8"]);

  const deltas = page.getByRole("list", { name: "Balance changes in the simulation" }).getByRole("listitem");
  await expect(deltas).toHaveCount(2);
  await expect(deltas.nth(0)).toContainText("ETH: -0.010021 (1.5 to 1.489979)");
  await expect(deltas.nth(0)).toContainText("1.489958 ETH if the maximum network fee is paid");
  await expect(deltas.nth(1)).toContainText("ETH: +0.01 (0 to 0.01)");

  await expect(page.getByText("Simulated at block 7654321")).toBeVisible();
});

test("a leg converted from dollars shows Go's conversion line under it", async ({ page }) => {
  await page.goto("/?state=payment-usd&shots=1&dialogs=accept");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await page.locator(".review-details > summary").click();
  const leg = page.locator("li").filter({ hasText: /^0\.01 ETH to/ });
  await expect(leg).toContainText("Converted from $23.4567891234 when the draft was made, at $2,345.67891234 per ETH");
  await expect(leg).toContainText("The draft sends exactly 0.01 ETH and does not follow later prices.");
});

test("a leg without a conversion shows no conversion line", async ({ page }) => {
  await page.goto("/?state=payment&shots=1&dialogs=accept");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await page.locator(".review-details > summary").click();
  await expect(page.getByRole("list", { name: "Calls your wallet will sign" })).toBeVisible();
  await expect(page.getByText(/Converted from/)).toHaveCount(0);
});

test("a first payment to an address shows its warning once", async ({ page }) => {
  await page.goto("/?state=payment-first&shots=1&dialogs=accept");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await expect(page.getByText("First payment to this address", { exact: true })).toBeVisible();
  await expect(page.getByText(/^First payment to this address from this account/)).toHaveCount(0);
});

test("Use allowance shows only with Go's offer and pays the draft after the dialog", async ({ page }) => {
  await page.goto("/?state=payment&shots=1&dialogs=accept");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "Continue to wallet" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Use allowance" })).toHaveCount(0);

  await page.goto("/?state=payment-allowance&shots=1&dialogs=accept");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await expect(page.getByText(/Your allowance can pay this draft: 0\.25 ETH left/)).toBeVisible();
  await page.getByRole("button", { name: "Use allowance" }).click();
  await expect(page.getByText("Allowance payment sent. Its status shows in the chat.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Use allowance" })).toHaveCount(0);
  await expect(page.getByRole("checkbox", { name: /0\.01 ETH to/ })).toHaveCount(0);
});

test("an allowance payment that no node acknowledged is not shown as sent, and Retry sending resends it", async ({ page }) => {
  await page.goto("/?state=payment-allowance-unsent&shots=1&dialogs=accept");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await page.getByRole("button", { name: "Use allowance" }).click();
  await expect(page.getByText(/^Allowance payment signed, but the network did not confirm that it received it\./)).toBeVisible();
  await expect(page.getByText("Allowance payment sent. Its status shows in the chat.")).toHaveCount(0);
  await expect(page.getByText(/The allowance payment of draft D1 is signed/)).toBeVisible();
  await page.getByRole("button", { name: "Retry sending" }).click();
  await expect(page.getByText("Allowance payment sent. Its status shows in the chat.")).toBeVisible();
  await expect(page.getByRole("button", { name: "Retry sending" })).toHaveCount(0);
});

test("an unknown delegation shows a warning on the wallet page", async ({ page }) => {
  await page.goto("/?state=delegated-unknown&shots=1");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const safety = page.getByRole("region", { name: "Account safety" });
  await expect(safety.getByText("Unknown delegation")).toBeVisible();
  await expect(safety.getByText("0xBAD0000000000000000000000000000000000001")).toBeVisible();
  await expect(safety.getByText(/Checked at block 7412903/)).toBeVisible();
});

test("an account without delegation says so", async ({ page }) => {
  await page.goto("/?state=wallet-connected&shots=1");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const safety = page.getByRole("region", { name: "Account safety" });
  await expect(safety.getByText("No delegation. Only your wallet can act for this account.")).toBeVisible();
  await expect(safety.getByText("Unknown delegation")).toHaveCount(0);
});

test("a name that does not point back needs the tick before the wallet opens", async ({ page }) => {
  await page.goto("/?state=payment-ens&shots=1&dialogs=accept&opms=300");
  await page.locator('[data-chat="conv_gas"]').click();
  await expect(page.getByRole("region", { name: "Review transfer", exact: true })).toBeVisible();
  await expect(page.locator(".rc-row").first()).toContainText("alice.eth");
  await expect(page.getByText("The name does not point back")).toBeVisible();
  const go = page.getByRole("button", { name: "Continue to wallet" });
  await expect(go).toBeDisabled();
  await page.getByRole("checkbox", { name: "I checked the address of this name" }).check();
  await expect(go).toBeEnabled();
  await go.press("Space", { delay: 1100 });
  await expect(page.getByRole("region", { name: "Payment progress" })).toBeVisible();
});

// ?accountSwitchMs moves the mock wallet to another account, and ?safetyMs slows the read
// of that account, so the card is caught while the new read runs.
test("after an account switch the safety card shows nothing of the previous account", async ({ page }) => {
  await page.goto("/?state=delegated-unknown&shots=1&accountSwitchMs=3000&safetyMs=3000");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const safety = page.getByRole("region", { name: "Account safety" });
  await expect(safety.getByText("Unknown delegation")).toBeVisible();
  await expect(safety.getByLabel("Checking the account")).toBeVisible();
  await expect(safety.getByText("Unknown delegation")).toHaveCount(0);
  await expect(safety.getByText("No delegation. Only your wallet can act for this account.")).toBeVisible();
});

test("a long amount stays inside the card and two warnings stand apart", async ({ page }) => {
  await page.goto("/?state=payment-ens&shots=1&dialogs=accept&amount=0.00389761626044305&firstToo=1");
  await page.locator('[data-chat="conv_gas"]').click();
  const card = page.getByRole("region", { name: "Review transfer", exact: true });
  await expect(card).toBeVisible();
  const amount = card.locator(".amt");
  const box = await card.boundingBox();
  const label = await amount.locator(".review-amount").boundingBox();
  expect(label!.x + label!.width).toBeLessThanOrEqual(box!.x + box!.width);
  // The asset stays on the amount's line.
  const input = await amount.locator("input").boundingBox();
  const asset = await amount.locator(".review-amount > span:not(.visually-hidden)").boundingBox();
  expect(Math.abs(asset!.y + asset!.height - (input!.y + input!.height))).toBeLessThan(8);
  const first = await page.locator(".banner", { hasText: "First payment to this address" }).boundingBox();
  const name = await page.locator(".banner", { hasText: "The name does not point back" }).boundingBox();
  expect(Math.abs(name!.y - (first!.y + first!.height))).toBeGreaterThanOrEqual(10);
  await page.locator(".banner").first().scrollIntoViewIfNeeded();
  await page.screenshot({ path: "/private/tmp/verity-review-warnings.png" });
  await amount.scrollIntoViewIfNeeded();
  await page.screenshot({ path: "/private/tmp/verity-review-amount.png" });
});
