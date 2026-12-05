import { expect, test } from "@playwright/test";

// Who can spend the account's tokens, on the mock "allowances" scenario
// (src/dev/mockBackend.ts): an unlimited Uniswap v3 allowance of USDC, an unnamed
// spender of WETH, and a WETH scan that has not reached its first block.
test("rows show the spender name or address and unlimited, and Revoke shows a pending state", async ({ page }) => {
  await page.goto("/?state=allowances&shots=1&dialogs=accept&opms=300");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();

  const rows = panel.getByRole("list", { name: "Allowances" }).getByRole("listitem");
  await expect(rows).toHaveCount(2);
  await expect(rows.nth(0)).toContainText("Unlimited USDC for Uniswap v3");
  await expect(rows.nth(1)).toContainText("2.5 WETH for 0x5A77000000000000000000000000000000000001");

  // The WETH scan is incomplete, and the panel says so next to the list.
  await expect(panel.getByText("This list may be missing older approvals")).toBeVisible();
  await expect(panel.getByRole("list", { name: "Tokens not fully checked" })).toContainText("WETH: approvals before block 7362904 are not checked yet.");
  await expect(panel.getByText(/Every listed token was checked/)).toHaveCount(0);

  await rows.nth(1).getByRole("button", { name: "Revoke" }).click();
  await expect(rows.nth(1).getByText("Revoke pending")).toBeVisible();
  await expect(rows.nth(1).getByRole("button", { name: "Revoke" })).toHaveCount(0);
  await expect(rows.nth(0).getByRole("button", { name: "Revoke" })).toBeDisabled();
});

test("a complete check says every token was checked", async ({ page }) => {
  await page.goto("/?state=allowances-clean&shots=1");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();
  await expect(panel.getByText("No allowance found for the checked blocks.")).toBeVisible();
  await expect(panel.getByText(/Every listed token was checked back to its first block/)).toBeVisible();
  await expect(panel.getByText("This list may be missing older approvals")).toHaveCount(0);
});

// The "sequence-stopped" scenario: calls sent one at a time stopped after the approval,
// and the call.sequence_stopped notice names the allowance left open. The wallet page
// shows it with a Revoke button that uses RevokeAllowance.
test("an allowance left by stopped calls shows a Revoke button that revokes it", async ({ page }) => {
  await page.goto("/?state=sequence-stopped&shots=1&dialogs=accept&opms=300");
  await expect(page.getByText("Some calls stopped part way, and an allowance is still open.")).toBeVisible();
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  const left = panel.getByRole("list", { name: "Allowances left by stopped calls" }).getByRole("listitem");
  await expect(left).toHaveCount(1);
  await expect(left.nth(0)).toContainText("Uniswap v3 can still spend your USDC. The calls stopped before this allowance was removed.");
  await left.nth(0).getByRole("button", { name: "Revoke" }).click();
  await expect(left.nth(0).getByText("Revoke pending")).toBeVisible();
  await expect(left.nth(0).getByRole("button", { name: "Revoke" })).toHaveCount(0);
});

// The "sequence-paused" scenario: the swap after a landed approval did not open because
// the fee rose. The wallet page names the call and the reason, offers Revoke for the
// allowance held open, and lets the user review the call again or cancel the rest.
test("calls that wait for the user show the step, the reason and the open allowance", async ({ page }) => {
  await page.goto("/?state=sequence-paused&shots=1&dialogs=accept&opms=300");
  await expect(page.getByText("Calls sent one at a time are waiting for you.")).toBeVisible();
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  const waiting = panel.getByRole("list", { name: "Calls waiting for you" }).getByRole("listitem");
  await expect(waiting).toHaveCount(1);
  await expect(waiting.nth(0)).toContainText("Call 2 of 2, a swap, did not open. The network fee rose since the last check.");
  await expect(waiting.nth(0)).toContainText("Uniswap v3 can spend your USDC until the next call runs.");
  await waiting.nth(0).getByRole("button", { name: "Review again" }).click();
  await expect(waiting).toHaveCount(0);
});

test("cancelling waiting calls shows the allowance they left with Revoke", async ({ page }) => {
  await page.goto("/?state=sequence-paused&shots=1&dialogs=accept&opms=300");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  const waiting = panel.getByRole("list", { name: "Calls waiting for you" }).getByRole("listitem");
  await expect(waiting).toHaveCount(1);
  await waiting.nth(0).getByRole("button", { name: "Cancel the rest" }).click();
  await expect(waiting).toHaveCount(0);
  const left = panel.getByRole("list", { name: "Allowances left by stopped calls" }).getByRole("listitem");
  await expect(left.nth(0)).toContainText("Uniswap v3 can still spend your USDC.");
  await expect(left.nth(0).getByRole("button", { name: "Revoke" })).toBeVisible();
});

// Each check of the allowances files its RPC reads under a record of its own, and a revoke
// shows the record of its call action.
test("a check and a revoke each show their record", async ({ page }) => {
  await page.goto("/?state=allowances&shots=1&dialogs=accept&opms=300");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();
  await panel.getByRole("button", { name: "Record", exact: true }).click();
  await expect(panel.getByText("Reached outside parties")).toBeVisible();
  await expect(panel.getByText("The RPC provider receives each read")).toBeVisible();

  const rows = panel.getByRole("list", { name: "Allowances" }).getByRole("listitem");
  await expect(rows.nth(1).getByRole("button", { name: "Record of the call" })).toHaveCount(0);
  await rows.nth(1).getByRole("button", { name: "Revoke" }).click();
  await rows.nth(1).getByRole("button", { name: "Record of the call" }).click();
  await expect(rows.nth(1).getByText("Reached outside parties")).toBeVisible();
  // The revoke's click, its dialog and the wallet's answer, linked by hash.
  await expect(rows.nth(1).getByText(/You clicked Revoke to set the \w+ allowance of \[SPENDER\] to 0\./)).toBeVisible();
  await expect(rows.nth(1).getByText("Revoke this allowance?")).toBeVisible();
  await expect(rows.nth(1).getByText(/Set the \w+ allowance of \[SPENDER\] to 0 through the \w+ token contract/)).toBeVisible();
  await expect(rows.nth(1).getByText(/^\[SPENDER\] is 0x[0-9a-fA-F]{40}$/)).toBeVisible();
});

test("the account safety check shows its record", async ({ page }) => {
  await page.goto("/?state=allowances&shots=1");
  await page.getByRole("navigation", { name: "App" }).getByRole("button", { name: /^Wallet/ }).click();
  const safety = page.getByRole("region", { name: "Account safety" });
  await safety.getByRole("button", { name: "Record", exact: true }).click();
  await expect(safety.getByText("Reached outside parties")).toBeVisible();
});

// A token whose scan reached its first block earlier, with newer blocks still to check,
// names the newest checked block instead of an older one.
test("a token with newer blocks to check says which blocks are missing", async ({ page }) => {
  await page.goto("/?state=allowances&shots=1");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();
  const missing = panel.getByRole("list", { name: "Tokens not fully checked" });
  await expect(missing).toContainText("DAI: approvals after block 7400000 are not checked yet.");
  await expect(missing).toContainText("WETH: approvals before block 7362904 are not checked yet.");
});

// ?revokeOutcome makes the mock wallet answer the revoke after opms, and the mock posts
// call.status_updated as Go's call tracker does.
test("a revoke that reverts on chain offers Revoke again and says why", async ({ page }) => {
  await page.goto("/?state=allowances&shots=1&dialogs=accept&opms=1000&revokeOutcome=reverted");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();
  const row = panel.getByRole("list", { name: "Allowances" }).getByRole("listitem").nth(1);
  await row.getByRole("button", { name: "Revoke" }).click();
  await expect(row.getByText("Revoke pending")).toBeVisible();
  await expect(panel.getByText("The revoke failed on chain. 0x5A77000000000000000000000000000000000001 can still spend your WETH.")).toBeVisible();
  await expect(row.getByText("Revoke pending")).toHaveCount(0);
  await expect(row.getByRole("button", { name: "Revoke" })).toBeEnabled();
});

test("a revoke that lands removes the row and says it is revoked", async ({ page }) => {
  await page.goto("/?state=allowances&shots=1&dialogs=accept&opms=1000&revokeOutcome=landed");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();
  const rows = panel.getByRole("list", { name: "Allowances" }).getByRole("listitem");
  await rows.nth(0).getByRole("button", { name: "Revoke" }).click();
  await expect(panel.getByText("Revoked. Uniswap v3 can no longer spend your USDC.")).toBeVisible();
  await expect(rows).toHaveCount(1);
  await expect(rows.nth(0)).toContainText("2.5 WETH");
});

test("a leftover allowance whose revoke the wallet did not send offers Revoke again", async ({ page }) => {
  await page.goto("/?state=sequence-stopped&shots=1&dialogs=accept&opms=1000&revokeOutcome=rejected");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  const left = panel.getByRole("list", { name: "Allowances left by stopped calls" }).getByRole("listitem");
  await left.nth(0).getByRole("button", { name: "Revoke" }).click();
  await expect(left.nth(0).getByText("Revoke pending")).toBeVisible();
  await expect(page.getByText("Your wallet did not send the revoke. Uniswap v3 can still spend your USDC.")).toBeVisible();
  await expect(left.nth(0).getByText("Revoke pending")).toHaveCount(0);
  await expect(left.nth(0).getByRole("button", { name: "Revoke" })).toBeEnabled();
});

test("a leftover allowance leaves the list once its revoke lands", async ({ page }) => {
  await page.goto("/?state=sequence-stopped&shots=1&dialogs=accept&opms=1000&revokeOutcome=landed");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  const left = panel.getByRole("list", { name: "Allowances left by stopped calls" }).getByRole("listitem");
  await left.nth(0).getByRole("button", { name: "Revoke" }).click();
  await expect(page.getByText("Revoked. Uniswap v3 can no longer spend your USDC.")).toBeVisible();
  await expect(panel.getByRole("list", { name: "Allowances left by stopped calls" })).toHaveCount(0);
});

// A revoke of the allowance that waiting calls hold open follows call.status_updated: when
// the wallet does not send it, Revoke comes back on the waiting card.
test("a failed revoke of the allowance that waiting calls hold open offers Revoke again", async ({ page }) => {
  await page.goto("/?state=sequence-paused&shots=1&dialogs=accept&opms=1000&revokeOutcome=rejected");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  const waiting = panel.getByRole("list", { name: "Calls waiting for you" }).getByRole("listitem");
  await waiting.nth(0).getByRole("button", { name: "Revoke" }).click();
  await expect(waiting.nth(0).getByText("Revoke pending")).toBeVisible();
  await expect(page.getByText("Your wallet did not send the revoke. Uniswap v3 can still spend your USDC.")).toBeVisible();
  await expect(waiting.nth(0).getByText("Revoke pending")).toHaveCount(0);
  await expect(waiting.nth(0).getByRole("button", { name: "Revoke" })).toBeEnabled();
});

// DA-146: an allowance on a token outside the app's list is marked unverified, shows the
// token by address only, offers no Revoke, and the panel says how far that scan reached.
test("an allowance on an unlisted token is unverified and cannot be revoked here", async ({ page }) => {
  await page.goto("/?state=allowances-unverified&shots=1");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();
  const rows = panel.getByRole("list", { name: "Allowances" }).getByRole("listitem");
  await expect(rows).toHaveCount(2);
  await expect(rows.nth(0)).toContainText("Unlimited USDC for Uniswap v3");
  await expect(rows.nth(0).getByRole("button", { name: "Revoke" })).toHaveCount(1);
  const unverified = rows.nth(1);
  await expect(unverified).toContainText("An unlimited amount of unverified token 0x7E00000000000000000000000000000000000001 for 0xD400000000000000000000000000000000000000");
  await expect(unverified.getByText("Unverified token", { exact: true })).toBeVisible();
  await expect(unverified.getByRole("button", { name: "Revoke" })).toHaveCount(0);
  await expect(panel.getByText(/An unverified token is a contract the app does not know/)).toBeVisible();
  await expect(panel.getByText(/Approvals on tokens outside the app's list are checked back to block 7362904/)).toBeVisible();
});

// DA-147: a token the provider rate-limited says why and the others still show; a provider
// that refuses the history search over every contract is named; and the walk of the wallet's
// own transactions (DA-148) shows its progress.
test("a provider limit is shown per token, and the walk of the wallet's transactions shows its progress", async ({ page }) => {
  await page.goto("/?state=allowances-provider&shots=1");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("button", { name: "Grants" }).click();
  const panel = page.getByRole("region", { name: "Who can spend your tokens" });
  await panel.getByRole("button", { name: "Check allowances" }).click();
  await expect(panel.getByRole("list", { name: "Allowances" }).getByRole("listitem")).toHaveCount(2);
  await expect(panel.getByText("Some tokens could not be checked")).toBeVisible();
  await expect(panel.getByRole("list", { name: "Tokens not checked" })).toContainText("USDC: your network provider is limiting requests.");
  await expect(panel.getByRole("list", { name: "Tokens not fully checked" })).toHaveCount(0);
  await expect(panel.getByText(/does not allow searching older approvals on tokens outside the app's list/)).toBeVisible();
  await expect(panel.getByText(/Walking your wallet's own transactions for approvals: 12 of 40/)).toBeVisible();
  await expect(panel.getByText(/Every listed token was checked/)).toHaveCount(0);
});
