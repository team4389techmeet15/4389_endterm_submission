// Unit tests for web/src/railgun_history.ts. Run: npm run test:unit
import { test } from "node:test";
import assert from "node:assert/strict";
import { historyWire } from "../src/railgun_history";

const usdc = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
const base = {
  txidVersion: "V2_PoseidonMerkle",
  version: 2,
  receiveERC20Amounts: [],
  transferERC20Amounts: [],
  changeERC20Amounts: [],
  unshieldERC20Amounts: [],
  receiveNFTAmounts: [],
  transferNFTAmounts: [],
  unshieldNFTAmounts: [],
};

test("history items become the wire shape Go checks, without memo text", () => {
  const out = historyWire([
    {
      ...base,
      txid: "ab".repeat(32),
      timestamp: 1790000000.7,
      blockNumber: 42,
      category: "TransferSendERC20s",
      transferERC20Amounts: [
        { tokenAddress: usdc, amount: 2500000n, recipientAddress: "0zkabc", walletSource: "x", memoText: "SECRET MEMO", hasValidPOIForActiveLists: true },
      ],
      changeERC20Amounts: [{ tokenAddress: usdc, amount: 5n, hasValidPOIForActiveLists: false }],
      broadcasterFeeERC20Amount: { tokenAddress: usdc, amount: 1n, hasValidPOIForActiveLists: false },
    },
  ] as never) as Record<string, unknown>[];
  assert.equal(out.length, 1);
  const it = out[0];
  assert.equal(it.category, "transfer_send");
  assert.equal(it.timestamp, 1790000000);
  assert.equal(it.blockNumber, 42);
  assert.deepEqual(it.amounts, [
    { kind: "send", token: usdc, amountHex: "0x2625a0", counterparty: "0zkabc", poiValid: true },
    { kind: "change", token: usdc, amountHex: "0x5", counterparty: "", poiValid: false },
    { kind: "fee", token: usdc, amountHex: "0x1", counterparty: "", poiValid: false },
  ]);
  assert.ok(!JSON.stringify(out).includes("SECRET MEMO"), "memo text left the engine");
});

test("unknown categories and missing block data", () => {
  const [it] = historyWire([{ ...base, txid: "cd".repeat(32), timestamp: undefined, blockNumber: undefined, category: "Unknown" }] as never) as Record<string, unknown>[];
  assert.equal(it.category, "unknown");
  assert.ok(!("timestamp" in it) && !("blockNumber" in it));
});

test("history is capped at 500 items and 32 amounts", () => {
  const many = Array.from({ length: 600 }, (_, i) => ({
    ...base,
    txid: i.toString(16).padStart(64, "0"),
    category: "ShieldERC20s",
    receiveERC20Amounts: Array.from({ length: 40 }, () => ({ tokenAddress: usdc, amount: 1n, hasValidPOIForActiveLists: true })),
  }));
  const out = historyWire(many as never) as { amounts: unknown[] }[];
  assert.equal(out.length, 500);
  assert.equal(out[0].amounts.length, 32);
});
