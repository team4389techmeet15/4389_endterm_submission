// Unit tests for web/src/railgun_sync.ts. Run: npm run test:unit
import { test } from "node:test";
import assert from "node:assert/strict";
import { scanOnce, scanRunning, syncWithDeadline } from "../src/railgun_sync";

function deferred() {
  let resolve!: () => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<void>((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}
const soon = (ms = 16_000) => Date.now() + ms; // syncWithDeadline keeps 15 s back

test("a timed-out sync leaves its scan running and the next sync joins it", async () => {
  const d = deferred();
  let starts = 0;
  const refresh = () => { starts++; return d.promise; };
  assert.equal(await syncWithDeadline("w1", soon(15_050), () => {}, refresh), false);
  assert.ok(scanRunning("w1"));
  const second = syncWithDeadline("w1", soon(60_000), () => {}, refresh);
  const third = syncWithDeadline("w1", soon(60_000), () => {}, refresh);
  d.resolve();
  assert.equal(await second, true);
  assert.equal(await third, true);
  assert.equal(starts, 1, "only one engine scan may run per wallet");
  assert.ok(!scanRunning("w1"));
});

test("a finished scan lets the next sync start a fresh one", async () => {
  let starts = 0;
  const refresh = async () => { starts++; };
  assert.equal(await syncWithDeadline("w2", soon(), () => {}, refresh), true);
  assert.equal(await syncWithDeadline("w2", soon(), () => {}, refresh), true);
  assert.equal(starts, 2);
});

test("a failed scan reports incomplete and is retried by the next sync", async () => {
  let starts = 0;
  const refresh = async () => { starts++; if (starts === 1) throw new Error("rpc down"); };
  assert.equal(await syncWithDeadline("w3", soon(), () => {}, refresh), false);
  assert.equal(await syncWithDeadline("w3", soon(), () => {}, refresh), true);
  assert.equal(starts, 2);
});

test("a refresh that throws synchronously does not wedge the wallet", async () => {
  let starts = 0;
  const refresh = () => { starts++; if (starts === 1) throw new Error("boom"); return Promise.resolve(); };
  assert.equal(await scanOnce("w4", refresh), false);
  assert.equal(await scanOnce("w4", refresh), true);
});

test("a deadline already past starts no scan", async () => {
  let starts = 0;
  assert.equal(await syncWithDeadline("w5", Date.now(), () => {}, async () => { starts++; }), false);
  assert.equal(starts, 0);
});

test("wallets scan independently", async () => {
  const a = deferred();
  let bStarts = 0;
  const pa = scanOnce("wa", () => a.promise);
  assert.equal(await scanOnce("wb", async () => { bStarts++; }), true);
  assert.equal(bStarts, 1);
  a.resolve();
  assert.equal(await pa, true);
});
