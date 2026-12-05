import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

// Bundle the pure helpers of the review card alone, without a browser.
const { outputFiles } = await build({
  entryPoints: ["src/lib/review.ts"],
  platform: "node",
  format: "esm",
  bundle: true,
  write: false,
});
const review = await import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));

const offer = { grantId: "g1", asset: "ETH", remaining: "0.25", expiresAt: 1_767_225_600, maxFeeEth: "0.005" };
const card = (extra = {}) => ({ id: "rev_1", riskHash: "ab", expiresAtMs: 2_000, legs: [], ...extra });

test("the button shows Go's offer only while the review can still be acted on", () => {
  assert.equal(review.canUseAllowance(card({ allowance: offer }), false, false, 1_000), true);
  assert.equal(review.canUseAllowance(card(), false, false, 1_000), false);
  assert.equal(review.canUseAllowance(card({ allowance: offer }), true, false, 1_000), false);
  assert.equal(review.canUseAllowance(card({ allowance: offer }), false, true, 1_000), false);
  assert.equal(review.canUseAllowance(card({ allowance: offer }), false, false, 2_000), false);
});

test("a refused click refreshes, withdraws the offer, or shows the error", () => {
  for (const code of ["review_expired", "review_changed", "nonce_changed"]) {
    assert.equal(review.allowanceRefusal(code), "refresh", code);
  }
  for (const code of ["allowance_unavailable", "grant_revoking", "unresolved_broadcast"]) {
    assert.equal(review.allowanceRefusal(code), "withdraw", code);
  }
  for (const code of ["allowance_declined", "allowance_busy", "signer_mismatch", "record_failed", ""]) {
    assert.equal(review.allowanceRefusal(code), "show", code);
  }
});

test("only an acknowledged allowance payment reads as sent", () => {
  assert.equal(review.allowanceResultText("submitted"), "Allowance payment sent. Its status shows in the chat.");
  for (const status of ["unacknowledged", "pending", ""]) {
    const text = review.allowanceResultText(status);
    assert.ok(!text.includes(" sent."), status);
    assert.match(text, /did not confirm that it received it/, status);
  }
  assert.equal(review.unsentAllowanceText({ draftId: "draft_1", ref: "D1", txHash: "0x" + "5e".repeat(32) }),
    "The allowance payment of draft D1 is signed, but the network did not confirm that it received it. " +
    "It may still arrive. Retry sending sends the same signed transaction again and never signs a new one.");
});

test("the offer's line names what is left, the end date and the fee cap", () => {
  assert.equal(review.allowanceText(offer),
    "Your allowance can pay this draft: 0.25 ETH left, until 2026-01-01. Its session key sends the payment and pays at most 0.005 ETH in network fees.");
});
