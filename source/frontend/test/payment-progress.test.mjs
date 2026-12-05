import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

const { outputFiles } = await build({ entryPoints: ["src/verity/paymentState.ts"], platform: "node", format: "esm", bundle: true, write: false });
const { paymentProgress, activities, receiptTotal } = await import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));

test("wallet waiting and unknown outcomes never appear confirmed", () => {
  assert.equal(paymentProgress({ state: "dispatching" }).stage, 0);
  assert.equal(paymentProgress({ state: "unknown", txHash: "0x1" }).label, "Checking status");
  assert.equal(paymentProgress({ state: "submitted", txHash: "0x1" }).stage, 2);
  // A successful receipt in one block is the last step: no wait for more blocks.
  assert.deepEqual(paymentProgress({ state: "included", txHash: "0x1" }), { state: "included", success: true, failed: false, stage: 3, label: "Succeeded" });
  assert.equal(paymentProgress({ state: "reverted", txHash: "0x1" }).stage, 2);
});

test("reverts and wallet replacements never produce a successful receipt", () => {
  for (const p of [{ status: "reverted" }, { status: "succeeded", outcome: "cancelled_in_wallet" }, { status: "succeeded", outcome: "replaced_by_other" }]) {
    assert.equal(paymentProgress(p).success, false);
    assert.equal(paymentProgress(p).failed, true);
  }
  assert.equal(paymentProgress({ status: "succeeded" }).stage, 3);
});

test("a receipt supersedes the pending snapshot and the latest activity remains last", () => {
  const pending = { reviewId: "a", state: "submitted" };
  const receipt = { reviewId: "a", status: "succeeded", details: { updatedAtMs: 10 } };
  const newer = { reviewId: "b", state: "dispatching", details: { updatedAtMs: 20 } };
  assert.deepEqual(activities({ pending: [pending, newer], receipts: [receipt] }), [receipt, newer]);
});

test("receipt totals preserve wei precision across native batches and exclude token transfers", () => {
  const receipt = { actualFeeWei: "468000000000000", details: { transfer: true, legs: [{ asset: "ETH", amount: "0.01" }] } };
  assert.equal(receiptTotal(receipt), "0.010468 ETH");
  assert.equal(receiptTotal({ ...receipt, details: { transfer: true, legs: [{ asset: "ETH", amount: "0.01" }, { asset: "ETH", amount: "0.000000004" }] } }), "0.010468004 ETH");
  assert.equal(receiptTotal({ ...receipt, details: { transfer: true, legs: [{ asset: "ETH", amount: "0.01" }, { asset: "USDC", amount: "1" }] } }), null);
  assert.equal(receiptTotal({ ...receipt, actualFeeWei: "1", details: { transfer: true, legs: [{ asset: "ETH", amount: "0.000000000000000001" }] } }), "0.000000000000000002 ETH");
  assert.equal(receiptTotal({ ...receipt, details: { transfer: true, legs: [{ asset: "USDC", amount: "1" }] } }), null);
  assert.equal(receiptTotal({ ...receipt, details: { transfer: false, legs: receipt.details.legs } }), null);
});
