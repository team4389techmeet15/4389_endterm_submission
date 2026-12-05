import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

const { outputFiles } = await build({ entryPoints: ["src/lib/paymentLink.ts"], platform: "node", format: "esm", bundle: true, write: false });
const { matchesPaymentLink } = await import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));
const to = "0x4590e901091b3Add6e99235c02C4BD8F496B2CaB";
const link = { to, chainId: 11155111, valueWei: "1", expiresAtMs: Date.now() + 120_000 };
const review = { chainId: 11155111, legs: [{ to, asset: "ETH", amount: "0.000000000000000001" }] };

test("review matching preserves exact wei and ignores address capitalization", () => {
  assert.equal(matchesPaymentLink(review, link), true);
  assert.equal(matchesPaymentLink({ ...review, legs: [{ ...review.legs[0], to: to.toLowerCase() }] }, link), true);
});

test("expired, changed, token and batch reviews never match a card request", () => {
  assert.equal(matchesPaymentLink(review, { ...link, expiresAtMs: Date.now() - 1 }), false);
  assert.equal(matchesPaymentLink({ ...review, chainId: 1 }, link), false);
  for (const changes of [{ amount: "1" }, { amount: "1e-18" }, { amount: "-1" }, { asset: "USDC" }, { to: "0x" + "0".repeat(40) }]) {
    assert.equal(matchesPaymentLink({ ...review, legs: [{ ...review.legs[0], ...changes }] }, link), false);
  }
  assert.equal(matchesPaymentLink({ ...review, legs: [...review.legs, ...review.legs] }, link), false);
});
