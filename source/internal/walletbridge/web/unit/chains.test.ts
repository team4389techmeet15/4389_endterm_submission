import { test } from "node:test";
import assert from "node:assert/strict";
import { ensureWalletChain } from "../src/chains";

type Call = { method: string; params?: unknown[] };

// fakeWallet answers eth_chainId with its chain, and wallet_switchEthereumChain with
// onSwitch, which may move the chain or throw.
function fakeWallet(chainHex: string, onSwitch: (target: string) => string) {
  const calls: Call[] = [];
  let chain = chainHex;
  const request = async (method: string, params?: unknown[]) => {
    calls.push({ method, params });
    if (method === "eth_chainId") return chain;
    if (method === "wallet_switchEthereumChain") {
      chain = onSwitch((params?.[0] as { chainId: string }).chainId);
      return null;
    }
    throw new Error("unexpected " + method);
  };
  return { request, calls };
}

const code = (err: unknown) => (err as { code?: number }).code ?? null;

test("a wallet on the approved chain is not asked to switch", async () => {
  const w = fakeWallet("0x14a34", (t) => t);
  assert.deepEqual(await ensureWalletChain(w.request, 84532, code), { ok: true, chainIdHex: "0x14a34" });
  assert.deepEqual(w.calls.map((c) => c.method), ["eth_chainId"]);
});

test("a wallet on another chain is asked to switch before signing", async () => {
  const w = fakeWallet("0xaa36a7", (t) => t);
  assert.deepEqual(await ensureWalletChain(w.request, 421614, code), { ok: true, chainIdHex: "0x66eee" });
  assert.deepEqual(w.calls, [
    { method: "eth_chainId", params: undefined },
    { method: "wallet_switchEthereumChain", params: [{ chainId: "0x66eee" }] },
    { method: "eth_chainId", params: undefined },
  ]);
});

test("4902 returns the steps to add the chain by hand, with no RPC URL and no add call", async () => {
  const w = fakeWallet("0xaa36a7", () => {
    throw { code: 4902 };
  });
  const got = await ensureWalletChain(w.request, 11155420, code);
  assert.equal(got.ok, false);
  if (got.ok) return;
  assert.equal(got.errorCode, "4902");
  assert.match(got.detailText, /Network Name: OP Sepolia/);
  assert.match(got.detailText, /Chain ID: 11155420 \(0xaa37dc\)/);
  assert.match(got.detailText, /RPC URL: enter your own RPC URL/);
  assert.ok(!w.calls.some((c) => c.method === "wallet_addEthereumChain"));
});

test("a wallet that ignores the switch is a chain mismatch", async () => {
  const w = fakeWallet("0xaa36a7", () => "0xaa36a7");
  const got = await ensureWalletChain(w.request, 84532, code);
  assert.equal(got.ok, false);
  assert.equal(!got.ok && got.errorCode, "chain_mismatch");
});

test("a rejected switch reports 4001", async () => {
  const w = fakeWallet("0xaa36a7", () => {
    throw { code: 4001 };
  });
  const got = await ensureWalletChain(w.request, 84532, code);
  assert.equal(!got.ok && got.errorCode, "4001");
});
