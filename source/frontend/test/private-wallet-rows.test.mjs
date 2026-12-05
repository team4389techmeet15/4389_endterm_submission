import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

const { outputFiles } = await build({ entryPoints: ["src/verity/agent/privateWalletRows.ts"], platform: "node", format: "esm", bundle: true, write: false });
const { rowsNow } = await import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));

const synced = { supported: true, enabled: true, exists: true, synced: true, scanComplete: true, scanPercent: -1 };
const failedShield = { kind: "shield", state: "failed", startedAtMs: 1000, endedAtMs: 1500 };

test("a balance question on a synced wallet shows no rows, even with an older failed shield", () => {
  assert.deepEqual(rowsNow({ ...synced, operation: failedShield }, 2000, false), { op: false, sync: false });
  // A routine background sync of a synced wallet is not news either.
  assert.deepEqual(rowsNow({ ...synced, engine: { running: true, syncing: true, percent: 40 } }, 2000, false), { op: false, sync: false });
});

test("a shield of this turn, one still moving and an unfinished sync are news", () => {
  assert.equal(rowsNow({ ...synced, operation: failedShield }, 900, false).op, true);
  assert.equal(rowsNow({ ...synced, operation: { kind: "shield", state: "sent", startedAtMs: 100 } }, 2000, false).op, true);
  assert.equal(rowsNow({ ...synced, scanComplete: false }, 2000, false).sync, true);
  assert.equal(rowsNow(synced, 2000, true).sync, true);
});

test("a wallet that is off or missing shows nothing", () => {
  assert.deepEqual(rowsNow({ ...synced, enabled: false, operation: failedShield }, 0, true), { op: false, sync: false });
});
