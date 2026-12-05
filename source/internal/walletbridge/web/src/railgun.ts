// Railgun engine for the wallet bridge page (DA-52). Bundled separately as
// embedded/railgun.js and loaded only for a railgun operation.
//
// Trust rules:
// - Go never sends the recovery phrase. It sends the viewing key for every operation and
//   the spending key only for a transfer (or once, to learn the spending public key).
//   Both live in this page's memory for one operation and are cleared afterwards.
// - Every network request goes to this origin: RPC, POI and the two allow-listed external
//   hosts (circuit artifacts, Railgun indexer) are rewritten to /railgun/p/<token>/...
//   and forwarded by Go through internal/egress. The page CSP blocks anything else.
// - Before the wallet is asked to sign, the exact calls go to Go for decoding and a
//   native confirmation (/review).

import { netStats, setProxyBase } from "./railgun-net";
import {
  ArtifactStore,
  gasEstimateForUnprovenTransfer,
  generateTransferProof,
  getWalletTransactionHistory,
  getEngine,
  getProver,
  loadProvider,
  populateProvedTransfer,
  populateShield,
  populateShieldBaseToken,
  refreshBalances,
  setLoggers,
  setOnUTXOMerkletreeScanCallback,
  startRailgunEngine,
} from "@railgun-community/wallet";
import { RailgunWallet, getPublicViewingKey } from "@railgun-community/engine";
import {
  EVMGasType,
  NETWORK_CONFIG,
  NetworkName,
  TXIDVersion,
  type MerkletreeScanUpdateEvent,
} from "@railgun-community/shared-models";
import { WalletNode, encodeAddress, getPublicSpendingKey, poseidon } from "../shim/railgun-internal";
import * as snarkjs from "snarkjs";
import LevelJS from "level-js";
import { syncWithDeadline } from "./railgun_sync";
import { historyWire } from "./railgun_history";
import { disableWorkers } from "./railgun_threads";

// Before any curve is built: proofs and their checks run single-threaded (railgun_threads.ts).
disableWorkers(globalThis);

export interface RailgunToken {
  symbol: string;
  address: string;
  decimals: number;
}

export interface RailgunSession {
  action: "sync" | "shield" | "transfer";
  from: string;
  chainId: number;
  walletId: string;
  viewingKeyHex: string;
  spendingKeyHex?: string;
  spendingPublicKeyHex?: string;
  shieldKeyHex?: string;
  token?: string;
  amountHex?: string;
  baseToken?: boolean;
  recipient?: string;
  tokens: RailgunToken[];
  proxyToken: string;
  deadlineMs: number;
}

export interface RailgunCall {
  to: string;
  data: string;
  valueHex: string;
}

export interface RailgunOutcome {
  status: "ok" | "rejected" | "error";
  errorCode?: string;
  zkAddress?: string;
  spendingPublicKeyHex?: string;
  balances?: { token: string; spendableHex: string; totalHex: string }[];
  scanComplete?: boolean;
  scanPercent?: number;
  // detail is shown in the page only (not sent to Go): the last sync status line.
  detail?: string;
  txHash?: string;
  batchCallId?: string;
}

export interface RailgunDeps {
  // request sends one allow-listed wallet RPC through the connected EIP-1193 provider.
  request(method: string, params?: unknown[]): Promise<unknown>;
  status(text: string, detail?: string): void;
  // callsStatus reads an EIP-5792 batch status from the wallet.
  callsStatus(id: string): Promise<{ state: "pending" | "confirmed" | "failed"; txHash?: string; errorCode?: string }>;
}

const NETWORK = NetworkName.EthereumSepolia;
const TXID = TXIDVersion.V2_PoseidonMerkle;
const WALLET_SOURCE = "accesslayer";
const SEPOLIA_CHAIN_ID = 11155111;
let engineReady: Promise<void> | null = null;
let scanProgress = 0;

function hexToBytes(hex: string): Uint8Array {
  const clean = hex.startsWith("0x") ? hex.slice(2) : hex;
  if (!/^[0-9a-fA-F]*$/.test(clean) || clean.length % 2 !== 0) {
    throw new Error("bad hex");
  }
  const out = new Uint8Array(clean.length / 2);
  for (let i = 0; i < out.length; i++) {
    out[i] = parseInt(clean.slice(2 * i, 2 * i + 2), 16);
  }
  return out;
}

function bytesToHex(b: Uint8Array): string {
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

function wipe(b?: Uint8Array): void {
  if (b) b.fill(0);
}

// Artifacts are cached in IndexedDB so each circuit downloads once.
function idbStore(name: string): { get(k: string): Promise<unknown>; put(k: string, v: unknown): Promise<void> } {
  const open = (): Promise<IDBDatabase> =>
    new Promise((resolve, reject) => {
      const req = indexedDB.open(name, 1);
      req.onupgradeneeded = () => req.result.createObjectStore("kv");
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    });
  const run = async <T>(mode: IDBTransactionMode, fn: (s: IDBObjectStore) => IDBRequest<T>): Promise<T> => {
    const db = await open();
    return new Promise((resolve, reject) => {
      const req = fn(db.transaction("kv", mode).objectStore("kv"));
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    });
  };
  return {
    get: (k) => run("readonly", (s) => s.get(k)),
    put: async (k, v) => {
      await run("readwrite", (s) => s.put(v, k));
    },
  };
}

function artifactStore(): ArtifactStore {
  const kv = idbStore("accesslayer-railgun-artifacts");
  return new ArtifactStore(
    async (path) => {
      const v = await kv.get(path);
      if (v instanceof Uint8Array) return v as unknown as Buffer;
      return typeof v === "string" ? v : null;
    },
    async (_dir, path, item) => kv.put(path, item),
    async (path) => (await kv.get(path)) !== undefined,
  );
}

// snarkjs runs single-threaded: the bridge CSP allows no workers (see also disableWorkers).
const groth16 = {
  fullProve: (inputs: unknown, wasm: unknown, zkey: unknown, logger?: unknown) =>
    (snarkjs.groth16.fullProve as (...a: unknown[]) => Promise<unknown>)(inputs, wasm, zkey, logger, {}, { singleThread: true }),
  verify: snarkjs.groth16.verify,
};

async function ensureEngine(proxyBase: string): Promise<void> {
  if (!engineReady) {
    engineReady = (async () => {
      setProxyBase(proxyBase);
      const db = new LevelJS("accesslayer-railgun-sepolia");
      // Sepolia requires a POI node at engine start. Without a configured aggregator, Go
      // refuses the page's POI requests, which a sync does not need.
      // shouldDebug forwards engine errors to setLoggers; only the engine page sets loggers.
      await startRailgunEngine(WALLET_SOURCE, db as never, true, artifactStore(), false, false, [
        `${window.location.origin}${proxyBase}/poi`,
      ]);
      getProver().setSnarkJSGroth16(groth16 as never);
      setOnUTXOMerkletreeScanCallback((e: MerkletreeScanUpdateEvent) => {
        scanProgress = e.progress ?? scanProgress;
      });
      await loadProvider(
        {
          chainId: SEPOLIA_CHAIN_ID,
          providers: [
            { provider: `${window.location.origin}${proxyBase}/rpc`, priority: 1, weight: 2, maxLogsPerBatch: 10, stallTimeout: 5000 },
          ],
        },
        NETWORK,
        15000,
      );
    })();
  }
  return engineReady;
}

// GoKeyedWallet is a Railgun wallet built from keys Go derived. It holds no mnemonic:
// the spending key is set for one transfer and cleared afterwards.
class GoKeyedWallet extends RailgunWallet {
  private spendingKey?: Uint8Array;

  setSpendingKey(key: Uint8Array): void {
    this.spendingKey = key;
  }

  clearSpendingKey(): void {
    wipe(this.spendingKey);
    this.spendingKey = undefined;
  }

  override async getSpendingKeyPair(): Promise<{ privateKey: Uint8Array; pubkey: [bigint, bigint] }> {
    if (!this.spendingKey) {
      throw new Error("spending key not provided for this operation");
    }
    return { privateKey: this.spendingKey, pubkey: getPublicSpendingKey(this.spendingKey) };
  }
}

function parsePublicSpendingKey(hex: string): [bigint, bigint] {
  if (!/^[0-9a-f]{128}$/.test(hex)) throw new Error("bad spending public key");
  return [BigInt("0x" + hex.slice(0, 64)), BigInt("0x" + hex.slice(64))];
}

function formatPublicSpendingKey(pub: [bigint, bigint]): string {
  return pub[0].toString(16).padStart(64, "0") + pub[1].toString(16).padStart(64, "0");
}

async function loadGoKeyedWallet(s: RailgunSession, spendingKey?: Uint8Array): Promise<{ wallet: GoKeyedWallet; spendingPublic: string }> {
  const viewingKey = hexToBytes(s.viewingKeyHex);
  const viewingKeyPair = { privateKey: viewingKey, pubkey: await getPublicViewingKey(viewingKey) };
  let spendingPublic: [bigint, bigint];
  if (s.spendingPublicKeyHex) {
    spendingPublic = parsePublicSpendingKey(s.spendingPublicKeyHex);
  } else if (spendingKey) {
    spendingPublic = getPublicSpendingKey(spendingKey);
  } else {
    throw new Error("no spending public key");
  }
  const engine = getEngine() as unknown as {
    db: unknown;
    prover: unknown;
    wallets: Record<string, unknown>;
    unloadWallet(id: string): void;
    loadWallet(w: unknown): Promise<void>;
  };
  if (engine.wallets[s.walletId]) {
    engine.unloadWallet(s.walletId);
  }
  const Ctor = GoKeyedWallet as unknown as new (...a: unknown[]) => GoKeyedWallet;
  const wallet = new Ctor(s.walletId, engine.db, viewingKeyPair, spendingPublic, undefined, engine.prover);
  if (spendingKey) wallet.setSpendingKey(spendingKey);
  await engine.loadWallet(wallet);
  return { wallet, spendingPublic: formatPublicSpendingKey(spendingPublic) };
}

// syncDetail is the live status line of a sync: progress, where the block scan is, and
// how the proxied requests fare, so a slow sync shows its cause.
function syncDetail(): string {
  const n = netStats();
  const parts = [`${Math.floor(scanProgress * 100)}% scanned.`];
  const at = n.scanFrom > 0 ? n.scanFrom : n.logsFrom;
  if (at > 0 && n.head > 0) {
    parts.push(`Reading block ${at.toLocaleString()} of ${n.head.toLocaleString()} (${Math.max(0, n.head - at).toLocaleString()} left).`);
  } else if (scanProgress < 0.5) {
    parts.push("Downloading Railgun history from the indexer.");
  }
  parts.push(`Indexer requests: ${n.indexerOk} ok, ${n.indexerFailed} failed.`);
  parts.push(`RPC requests: ${n.rpcOk} ok, ${n.rpcFailed} failed, ${n.rpcSlow} over 5 s` +
    (n.rpcSlow > 0 ? ` (${n.rpcSlowUpstream} slow at your RPC, ${n.rpcSlow - n.rpcSlowUpstream} waiting in Access Layer).` : "."));
  if (n.upstreamCount > 0) {
    const avg = n.upstreamMsTotal / n.upstreamCount / 1000;
    parts.push(`Your RPC answers in ${avg.toFixed(1)} s on average${avg > 3 ? "; a faster RPC, or turning Tor off, makes syncing much quicker" : ""}.`);
  }
  return parts.join(" ");
}

function syncUntil(walletId: string, deadlineMs: number, deps: RailgunDeps): Promise<boolean> {
  return syncWithDeadline(
    walletId,
    deadlineMs,
    () => deps.status("Syncing the private balance...", syncDetail()),
    () => refreshBalances(NETWORK_CONFIG[NETWORK].chain, [walletId]),
  );
}

async function balances(wallet: GoKeyedWallet, tokens: RailgunToken[]): Promise<RailgunOutcome["balances"]> {
  const chain = NETWORK_CONFIG[NETWORK].chain;
  const spendable = await wallet.getTokenBalances(TXID, chain, true);
  const total = await wallet.getTokenBalances(TXID, chain, false);
  const pick = (b: Record<string, { balance: bigint; tokenData: { tokenAddress: string } }>, addr: string): bigint => {
    for (const v of Object.values(b)) {
      if (v.tokenData.tokenAddress.toLowerCase() === addr.toLowerCase()) return v.balance;
    }
    return 0n;
  };
  return tokens.map((t) => ({
    token: t.address,
    spendableHex: "0x" + pick(spendable as never, t.address).toString(16),
    totalHex: "0x" + pick(total as never, t.address).toString(16),
  }));
}

async function review(proxyBase: string, calls: RailgunCall[]): Promise<boolean> {
  const resp = await fetch(`${proxyBase}/review`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ calls }),
    cache: "no-store",
  });
  if (!resp.ok) return false;
  const body = (await resp.json()) as { approved?: boolean };
  return body.approved === true;
}

const ERC20_APPROVE_SELECTOR = "095ea7b3";

function approveCall(token: string, spender: string, amount: bigint): RailgunCall {
  const data = "0x" + ERC20_APPROVE_SELECTOR + spender.slice(2).toLowerCase().padStart(64, "0") + amount.toString(16).padStart(64, "0");
  return { to: token, data, valueHex: "0x0" };
}

function toCall(tx: { to?: string | null; data?: string | null; value?: bigint | null }): RailgunCall {
  if (!tx.to || !tx.data) throw new Error("engine returned an incomplete transaction");
  return { to: tx.to, data: tx.data, valueHex: "0x" + (tx.value ?? 0n).toString(16) };
}

async function sendOne(deps: RailgunDeps, from: string, call: RailgunCall): Promise<string> {
  const hash = await deps.request("eth_sendTransaction", [{ from, to: call.to, data: call.data, value: call.valueHex }]);
  if (typeof hash !== "string" || !/^0x[0-9a-fA-F]{64}$/.test(hash)) throw new Error("wallet returned no transaction hash");
  return hash;
}

async function sendAtomic(deps: RailgunDeps, from: string, calls: RailgunCall[]): Promise<string> {
  const resp = await deps.request("wallet_sendCalls", [
    {
      version: "2.0.0",
      from,
      chainId: "0x" + SEPOLIA_CHAIN_ID.toString(16),
      atomicRequired: true,
      calls: calls.map((c) => ({ to: c.to, data: c.data, value: c.valueHex })),
    },
  ]);
  const id = typeof resp === "string" ? resp : (resp as { id?: unknown })?.id;
  if (typeof id !== "string" || id.length === 0 || id.length > 256) throw new Error("wallet returned no batch id");
  return id;
}

async function feeData(proxyBase: string): Promise<{ maxFeePerGas: bigint; maxPriorityFeePerGas: bigint }> {
  const rpc = (method: string, params: unknown[]) => proxyRPC(proxyBase, method, params);
  const tip = BigInt((await rpc("eth_maxPriorityFeePerGas", [])) as string);
  const block = (await rpc("eth_getBlockByNumber", ["latest", false])) as { baseFeePerGas: string };
  return { maxPriorityFeePerGas: tip, maxFeePerGas: BigInt(block.baseFeePerGas) * 2n + tip };
}

async function proxyRPC(proxyBase: string, method: string, params: unknown[]): Promise<unknown> {
  const resp = await fetch(`${proxyBase}/rpc`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method, params }),
  });
  if (!resp.ok) throw new Error("rpc proxy refused the request");
  return ((await resp.json()) as { result?: unknown }).result;
}

// transferSyncBudget: how long a transfer waits for its catch-up sync (15 s of it is kept
// back by syncWithDeadline) before it answers railgun_sync_incomplete.
const TRANSFER_SYNC_BUDGET_MS = 3 * 60 * 1000;

const sleep = (ms: number) => new Promise((resolve) => window.setTimeout(resolve, ms));

// waitMined polls the receipt of hash until it is mined, it times out, or the
// operation deadline nears. It returns "ok", "reverted" or "timeout".
async function waitMined(proxyBase: string, hash: string, deadlineMs: number): Promise<"ok" | "reverted" | "timeout"> {
  while (Date.now() < deadlineMs - 60000) {
    const r = (await proxyRPC(proxyBase, "eth_getTransactionReceipt", [hash]).catch(() => null)) as { status?: string } | null;
    if (r && typeof r.status === "string") return r.status === "0x1" ? "ok" : "reverted";
    await sleep(4000);
  }
  return "timeout";
}

// waitBatch polls an EIP-5792 batch until the wallet reports it mined or failed.
async function waitBatch(deps: RailgunDeps, id: string, deadlineMs: number): Promise<{ state: "ok" | "reverted" | "timeout"; txHash?: string }> {
  while (Date.now() < deadlineMs - 60000) {
    const st = await deps.callsStatus(id).catch(() => ({ state: "pending" as const }));
    if (st.state === "confirmed") return { state: "ok", txHash: st.txHash };
    if (st.state === "failed") return { state: "reverted" };
    await sleep(3000);
  }
  return { state: "timeout" };
}

// afterSend waits for a sent transaction, then syncs so the result carries the new
// balances. A reverted transaction is an error; a slow one is reported as sent.
async function afterSend(
  s: RailgunSession, deps: RailgunDeps, wallet: GoKeyedWallet, proxyBase: string, sent: RailgunOutcome, mined: "ok" | "reverted" | "timeout",
): Promise<RailgunOutcome> {
  if (mined === "reverted") return { status: "error", errorCode: "railgun_tx_reverted" };
  if (mined === "timeout") return sent;
  deps.status("Transaction confirmed. Updating the private balance...", "This uses the same sync as the Sync button.");
  const complete = await syncUntil(s.walletId, s.deadlineMs, deps);
  const scanPercent = complete ? 100 : Math.max(0, Math.min(99, Math.floor(scanProgress * 100)));
  return { ...sent, scanComplete: complete, scanPercent, balances: complete ? await balances(wallet, s.tokens) : undefined, detail: syncDetail() };
}

function isUserRejection(err: unknown): boolean {
  const code = (err as { code?: unknown })?.code;
  return code === 4001 || code === "ACTION_REJECTED";
}

// buildShieldCalls builds a shield to zkAddress: approve and shield for an ERC-20, or one
// relay-adapt multicall that wraps and shields ETH.
async function buildShieldCalls(zkAddress: string, shieldKeyHex: string, baseToken: boolean, token: string | undefined, amount: bigint): Promise<RailgunCall[]> {
  const shieldKey = "0x" + shieldKeyHex;
  const cfg = NETWORK_CONFIG[NETWORK];
  if (baseToken) {
    const { transaction } = await populateShieldBaseToken(TXID, NETWORK, zkAddress, shieldKey, {
      tokenAddress: cfg.baseToken.wrappedAddress,
      amount,
    });
    return [toCall(transaction)];
  }
  if (!token) throw new Error("no token");
  const { transaction } = await populateShield(TXID, NETWORK, shieldKey, [{ tokenAddress: token, amount, recipientAddress: zkAddress }], []);
  return [approveCall(token, cfg.proxyContract, amount), toCall(transaction)];
}

// buildTransferCall proves a private transfer from the loaded wallet, which must hold the
// spending key and be synced.
async function buildTransferCall(
  proxyBase: string, walletId: string, token: string, amount: bigint, recipient: string, status: (text: string, detail?: string) => void,
): Promise<RailgunCall> {
  const recipients = [{ tokenAddress: token, amount, recipientAddress: recipient }];
  const fees = await feeData(proxyBase);
  const original = { evmGasType: EVMGasType.Type2, gasEstimate: 0n, ...fees } as const;
  status("Estimating gas...");
  const est = await gasEstimateForUnprovenTransfer(TXID, NETWORK, walletId, "", undefined, recipients, [], original as never, undefined, true);
  status("Generating the zero-knowledge proof...", "This takes up to a few minutes.");
  await generateTransferProof(TXID, NETWORK, walletId, "", false, undefined, recipients, [], undefined, true, undefined, (p: number) =>
    status("Generating the zero-knowledge proof...", `${Math.round(p)}%`),
  );
  const { transaction } = await populateProvedTransfer(TXID, NETWORK, walletId, false, undefined, recipients, [], undefined, true, undefined, {
    ...original,
    gasEstimate: est.gasEstimate,
  } as never);
  return toCall(transaction);
}

export async function run(s: RailgunSession, deps: RailgunDeps): Promise<RailgunOutcome> {
  const proxyBase = `/railgun/p/${s.proxyToken}`;
  if (s.chainId !== SEPOLIA_CHAIN_ID || !/^[0-9a-f]{64}$/.test(s.proxyToken)) {
    return { status: "error", errorCode: "railgun_bad_session" };
  }
  const spendingKey = s.spendingKeyHex ? hexToBytes(s.spendingKeyHex) : undefined;
  s.spendingKeyHex = undefined;
  let wallet: GoKeyedWallet | undefined;
  try {
    deps.status("Starting the Railgun engine...", "Circuit files download once through Access Layer and are cached.");
    await ensureEngine(proxyBase);
    const loaded = await loadGoKeyedWallet(s, spendingKey);
    wallet = loaded.wallet;
    const zkAddress = wallet.getAddress(NETWORK_CONFIG[NETWORK].chain);
    const base: RailgunOutcome = { status: "ok", zkAddress, spendingPublicKeyHex: loaded.spendingPublic };

    if (s.action === "sync") {
      const complete = await syncUntil(s.walletId, s.deadlineMs, deps);
      const scanPercent = complete ? 100 : Math.max(0, Math.min(99, Math.floor(scanProgress * 100)));
      return { ...base, scanComplete: complete, scanPercent, balances: complete ? await balances(wallet, s.tokens) : undefined, detail: syncDetail() };
    }

    const amount = BigInt(s.amountHex ?? "0x0");
    if (amount <= 0n) return { status: "error", errorCode: "railgun_bad_amount" };

    if (s.action === "shield") {
      if (!s.baseToken && !s.token) return { status: "error", errorCode: "railgun_bad_token" };
      const calls = await buildShieldCalls(zkAddress, s.shieldKeyHex ?? "", s.baseToken === true, s.token, amount);
      deps.status("Confirm the shield in Access Layer.", "Access Layer decodes the transaction before your wallet sees it.");
      if (!(await review(proxyBase, calls))) return { status: "rejected", errorCode: "railgun_review_declined" };
      deps.status("Approve the shield in your wallet.");
      if (calls.length === 1) {
        const txHash = await sendOne(deps, s.from, calls[0]!);
        deps.status("Waiting for the shield to be mined...", txHash);
        return afterSend(s, deps, wallet, proxyBase, { ...base, txHash }, await waitMined(proxyBase, txHash, s.deadlineMs));
      }
      const batchCallId = await sendAtomic(deps, s.from, calls);
      deps.status("Waiting for the shield to be mined...");
      const batch = await waitBatch(deps, batchCallId, s.deadlineMs);
      return afterSend(s, deps, wallet, proxyBase, { ...base, batchCallId, txHash: batch.txHash }, batch.state);
    }

    if (s.action === "transfer") {
      if (!spendingKey || !s.token || !s.recipient) return { status: "error", errorCode: "railgun_bad_transfer" };
      if (!(await syncUntil(s.walletId, s.deadlineMs, deps))) return { ...base, status: "error", errorCode: "railgun_sync_incomplete", scanComplete: false };
      const call = await buildTransferCall(proxyBase, s.walletId, s.token, amount, s.recipient, deps.status);
      wallet.clearSpendingKey();
      deps.status("Confirm the private transfer in Access Layer.");
      if (!(await review(proxyBase, [call]))) return { status: "rejected", errorCode: "railgun_review_declined" };
      deps.status("Approve the transaction in your wallet.", "Your public address pays the network fee and is visible on chain.");
      const txHash = await sendOne(deps, s.from, call);
      deps.status("Waiting for the private transfer to be mined...", txHash);
      return afterSend(s, deps, wallet, proxyBase, { ...base, txHash }, await waitMined(proxyBase, txHash, s.deadlineMs));
    }
    return { status: "error", errorCode: "railgun_unknown_action" };
  } catch (err) {
    if (isUserRejection(err)) return { status: "rejected", errorCode: "user_rejected" };
    const msg = err instanceof Error ? err.message : "";
    return { status: "error", errorCode: /proof|prove/i.test(msg) ? "railgun_proof_failed" : "railgun_failed" };
  } finally {
    wallet?.clearSpendingKey();
    wipe(spendingKey);
    s.viewingKeyHex = "";
    if (wallet) {
      // The tab stays open after the operation; drop the viewing key pair from the engine too.
      try {
        (getEngine() as unknown as { unloadWallet(id: string): void }).unloadWallet(s.walletId);
      } catch {
        // The engine is gone already, so nothing holds the wallet.
      }
    }
  }
}

// addressForKeys derives the 0zk address and spending public key from Go keys without a
// network, for the headless browser check in railgun_browser_test.go.
export async function addressForKeys(viewingKeyHex: string, spendingKeyHex: string): Promise<{ zkAddress: string; spendingPublicKeyHex: string }> {
  const viewingKey = hexToBytes(viewingKeyHex);
  const spendingKey = hexToBytes(spendingKeyHex);
  const spendingPublic = getPublicSpendingKey(spendingKey);
  const nullifyingKey = poseidon([BigInt("0x" + bytesToHex(viewingKey))]);
  const masterPublicKey = WalletNode.getMasterPublicKey(spendingPublic, nullifyingKey);
  const zkAddress = encodeAddress({ masterPublicKey, viewingPublicKey: await getPublicViewingKey(viewingKey), chain: NETWORK_CONFIG[NETWORK].chain });
  wipe(spendingKey);
  wipe(viewingKey);
  return { zkAddress, spendingPublicKeyHex: formatPublicSpendingKey(spendingPublic) };
}

interface EngineSession {
  sessionToken: string;
  proxyToken: string;
  walletId: string;
  chainId: number;
  viewingKeyHex: string;
  spendingKeyHex?: string;
  spendingPublicKeyHex?: string;
  tokens: RailgunToken[];
}

interface EngineCommand {
  id: string;
  kind: "idle" | "sync" | "shield" | "transfer" | "history";
  token?: string;
  baseToken?: boolean;
  amountHex?: string;
  recipient?: string;
  shieldKeyHex?: string;
  spendingKeyHex?: string;
}

// engineMain runs the background engine (DA-54) in the hidden in-app web view at
// /engine. It claims a session with the one-time token in the URL fragment, then serves
// Go's commands from a long poll until Go stops it. It holds the viewing key while it
// runs; a spending key only for the length of one transfer command.
export async function engineMain(): Promise<void> {
  const bootstrap = window.location.hash.slice(1);
  history.replaceState(null, "", "/engine");
  if (!/^[0-9a-f]{64}$/.test(bootstrap)) return;
  const post = (path: string, body: unknown, session?: string): Promise<Response> =>
    fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json", ...(session ? { "X-Bridge-Session": session } : {}) },
      body: JSON.stringify(body),
      cache: "no-store",
    });
  const resp = await post("/engine/session", { token: bootstrap });
  if (!resp.ok) return;
  const sess = (await resp.json()) as EngineSession;
  if (sess.chainId !== SEPOLIA_CHAIN_ID || !/^[0-9a-f]{64}$/.test(sess.proxyToken) || !/^[0-9a-f]{64}$/.test(sess.sessionToken)) return;
  const session = sess.sessionToken;
  const proxyBase = `/railgun/p/${sess.proxyToken}`;

  let lastDetail = "Starting the Railgun engine.";
  let percent = 0;
  const sendStatus = () => post("/engine/status", { scanPercent: percent, detail: lastDetail }, session).catch(() => undefined);
  // A heartbeat keeps Go's view of the engine fresh during long syncs and proofs.
  const heartbeat = window.setInterval(() => void sendStatus(), 5000);
  // Engine errors go to the app's diagnostics log. Without this, a failed Proof of
  // Innocence step leaves no trace. Debug lines are dropped: some dump whole private
  // transactions (txid, commitments, nullifiers), which would tie this wallet to them.
  const sendLog = (line: string) =>
    post("/engine/status", { scanPercent: percent, detail: lastDetail, log: line.slice(0, 400) }, session).catch(() => undefined);
  setLoggers(
    () => undefined,
    (err: unknown) => void sendLog(`error: ${errorText(err)}`),
  );
  const deps: RailgunDeps = {
    request: () => Promise.reject(new Error("the background engine has no wallet")),
    status: (text, detail) => {
      lastDetail = detail ? `${text} ${detail}` : text;
      percent = Math.max(0, Math.min(100, Math.floor(scanProgress * 100)));
    },
    callsStatus: () => Promise.reject(new Error("the background engine has no wallet")),
  };

  let wallet: GoKeyedWallet;
  let zkAddress: string;
  let spendingPublic: string;
  try {
    await ensureEngine(proxyBase);
    const firstKey = sess.spendingKeyHex ? hexToBytes(sess.spendingKeyHex) : undefined;
    sess.spendingKeyHex = undefined;
    const loaded = await loadGoKeyedWallet({ walletId: sess.walletId, viewingKeyHex: sess.viewingKeyHex, spendingPublicKeyHex: sess.spendingPublicKeyHex } as RailgunSession, firstKey);
    sess.viewingKeyHex = "";
    wallet = loaded.wallet;
    // The first key was only needed to learn the spending public key.
    wallet.clearSpendingKey();
    wipe(firstKey);
    spendingPublic = loaded.spendingPublic;
    zkAddress = wallet.getAddress(NETWORK_CONFIG[NETWORK].chain);
  } catch {
    window.clearInterval(heartbeat);
    return;
  }

  for (;;) {
    let cmd: EngineCommand;
    try {
      const next = await post("/engine/next", {}, session);
      if (!next.ok) break; // Go stopped this engine or quit.
      cmd = (await next.json()) as EngineCommand;
    } catch {
      break;
    }
    if (cmd.kind === "idle") continue;
    let reply: Record<string, unknown>;
    let spendingKey: Uint8Array | undefined;
    try {
      const amount = BigInt(cmd.amountHex ?? "0x0");
      if (cmd.kind === "sync") {
        const complete = await syncUntil(sess.walletId, Date.now() + 10 * 60 * 1000, deps);
        percent = complete ? 100 : Math.max(0, Math.min(99, Math.floor(scanProgress * 100)));
        lastDetail = complete ? "Private balance synced." : syncDetail();
        reply = {
          status: "ok", zkAddress, spendingPublicKey: spendingPublic, scanComplete: complete, scanPercent: percent,
          balances: complete ? await balances(wallet, sess.tokens) : undefined,
        };
      } else if (cmd.kind === "history") {
        // Decrypted locally with the viewing key this engine already holds (DA-80).
        const items = await getWalletTransactionHistory(NETWORK_CONFIG[NETWORK].chain, sess.walletId, undefined);
        reply = { status: "ok", history: historyWire(items) };
      } else if (cmd.kind === "shield") {
        if (amount <= 0n) throw new Error("bad amount");
        reply = { status: "ok", calls: await buildShieldCalls(zkAddress, cmd.shieldKeyHex ?? "", cmd.baseToken === true, cmd.token, amount) };
      } else if (cmd.kind === "transfer") {
        if (amount <= 0n || !cmd.token || !cmd.recipient || !cmd.spendingKeyHex) throw new Error("bad transfer");
        spendingKey = hexToBytes(cmd.spendingKeyHex);
        cmd.spendingKeyHex = undefined;
        wallet.setSpendingKey(spendingKey);
        // The engine is kept in sync, so this catches up only the latest blocks. A long scan
        // still running answers railgun_sync_incomplete quickly, so the time goes to the proof.
        if (!(await syncUntil(sess.walletId, Date.now() + TRANSFER_SYNC_BUDGET_MS, deps))) {
          reply = { status: "error", errorCode: "railgun_sync_incomplete" };
        } else {
          reply = { status: "ok", calls: [await buildTransferCall(proxyBase, sess.walletId, cmd.token, amount, cmd.recipient, deps.status)] };
        }
      } else {
        reply = { status: "error", errorCode: "railgun_unknown_command" };
      }
    } catch (err) {
      const msg = err instanceof Error ? err.message : "";
      reply = { status: "error", errorCode: /proof|prove/i.test(msg) ? "railgun_proof_failed" : "railgun_failed" };
    } finally {
      wallet.clearSpendingKey();
      wipe(spendingKey);
      cmd.shieldKeyHex = undefined;
    }
    const sent = await post("/engine/reply", { id: cmd.id, ...reply }, session).catch(() => null);
    if (sent && sent.status === 410) break;
    void sendStatus();
  }
  window.clearInterval(heartbeat);
}

(globalThis as unknown as { AccessLayerRailgun: unknown }).AccessLayerRailgun = { run, addressForKeys, engineMain };

// errorText is an error's message plus its causes' messages, for the diagnostics log.
function errorText(err: unknown): string {
  const parts: string[] = [];
  for (let e: unknown = err, i = 0; e !== undefined && e !== null && i < 4; i++) {
    parts.push(e instanceof Error ? e.message : String(e));
    e = e instanceof Error ? e.cause : undefined;
  }
  return parts.join(" <- ");
}
