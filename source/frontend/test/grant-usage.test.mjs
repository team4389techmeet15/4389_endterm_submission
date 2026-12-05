import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

const { outputFiles } = await build({ entryPoints: ["src/lib/grantUsage.ts"], platform: "node", format: "esm", bundle: true, write: false });
const { grantUsageProgress } = await import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));

test("zero, partial and exhausted usage map to accurate percentages", () => {
  for (const [spent, remaining, expected] of [["0", "25", 0], ["6.25", "18.75", 25], ["25", "0", 100]]) {
    assert.equal(grantUsageProgress({ spent, remaining, limit: "25" }).percent, expected);
  }
});
test("a recurring budget names the period instead of claiming lifetime usage", () => {
  assert.equal(grantUsageProgress({ spent: "10", remaining: "15", limit: "25", periodSeconds: 3600 }).label, "40% used this period");
});
test("wei precision does not round a tiny spend into an unused grant", () => {
  assert.equal(grantUsageProgress({ spent: "0.000000000000000001", remaining: "0.999999999999999999", limit: "1" }).label, "<0.1% used");
});
test("missing and inconsistent snapshots do not produce invented progress", () => {
  for (const usage of [undefined, { spent: "2", remaining: "4", limit: "5" }, { spent: "0", remaining: "0", limit: "0" }, { spent: "NaN", remaining: "4", limit: "5" }]) assert.equal(grantUsageProgress(usage), null);
});
