import { startWalletBackground } from "./background";
import { FLASH_INIT_HEX_LENGTH, prepareSignCall, type SessionSignCall } from "./defi";
import { prepareDisableGrant, type SessionDisableGrant } from "./disable";
import { prepareSendCalls, type SessionSendCalls } from "./pairs";
import { verifyMorpho, verifyMorphoBatch } from "./morpho";
import { ensureWalletChain } from "./chains";

interface EIP1193Provider {
  request(args: { method: string; params?: unknown[] }): Promise<unknown>;
}

interface EIP6963ProviderInfo {
  uuid?: string;
  name?: string;
  rdns?: string;
  icon?: string;
}

interface EIP6963ProviderDetail {
  info: EIP6963ProviderInfo;
  provider: EIP1193Provider;
}

export interface CallSummary {
  kind:
    | "eth" | "erc20" | "swap" | "approve" | "sell" | "trade" | "lend_approve" | "lend_supply" | "lend_withdraw"
    | "stake_submit" | "stake_approve" | "stake_wrap" | "stake_unwrap"
    | "flash_deploy" | "flash_arb" | "bridge_deposit" | "cctp_approve" | "cctp_burn" | "gmx_order" | "gmx_cancel"
    | "weth_wrap" | "upgrade"
    | "lp_approve" | "lp_mint" | "lp_increase" | "lp_decrease" | "lp_collect" | "lp_burn"
    | "morpho_approve" | "morpho_vault_deposit" | "morpho_vault_withdraw" | "morpho_vault_redeem"
    | "morpho_supply" | "morpho_withdraw" | "morpho_collateral_supply" | "morpho_collateral_withdraw"
    | "morpho_borrow" | "morpho_repay"
    | "morpho_market_create" | "morpho_liquidate" | "morpho_vault_create" | "morpho_approve_vault"
    | "morpho_myvault_deposit" | "morpho_myvault_withdraw" | "morpho_myvault_redeem"
    | "morpho_vault_cap" | "morpho_vault_accept_cap" | "morpho_vault_queue" | "morpho_vault_reallocate"
    | "morpho_vault_fee_recipient" | "morpho_vault_fee" | "morpho_vault_name" | "morpho_vault_symbol";
  asset: string;
  recipient?: string;
  amount: string;
  token?: string;
  decimals: number;
  // Trade fields (DA-84).
  assetOut?: string;
  tokenOut?: string;
  minOut?: string;
  decimalsOut?: number;
  spender?: string;
  receiver?: string;
  source?: string;
  loanFee?: number;
  buyFee?: number;
  sellFee?: number;
  minProfit?: string;
  destination?: string;
  domain?: number;
  maxFee?: string;
  finality?: number;
  market?: string;
  side?: string;
  orderType?: number;
  sizeUsd?: string;
  tick?: number;
  liquidity?: string;
  trigger?: string;
  acceptable?: string;
  executionFee?: string;
  lpData?: string;
}

export interface SessionCall {
  to: string;
  valueHex: string;
  dataHex: string;
  summary: CallSummary;
}

interface SessionSignTx {
  from: string;
  to: string;
  valueHex: string;
  dataHex: string;
  maxFeePerGasHex?: string;
  maxPriorityFeePerGasHex?: string;
  summary: CallSummary;
}

interface SessionSendBatch {
  from: string;
  calls: SessionCall[];
}

interface SessionRequestGrant {
  from: string;
  sessionSigner: string;
  permissionType:
    | "native-token-periodic"
    | "erc20-token-periodic"
    | "native-token-allowance"
    | "erc20-token-allowance";
  asset: string;
  token?: string;
  decimals: number;
  recipients: string[];
  x402?: boolean;
  allowanceHex?: string;
  periodAmountHex?: string;
  periodSeconds: number;
  startTime: number;
  expiry: number;
  justification?: string;
}

// Railgun operation payload (DA-52); the module in railgun.ts defines the full shape.
interface SessionRailgun {
  action: "sync" | "shield" | "transfer" | "send";
  from: string;
  chainId: number;
  [key: string]: unknown;
}

interface RailgunModule {
  run(
    session: SessionRailgun,
    deps: {
      request(method: string, params?: unknown[]): Promise<unknown>;
      status(text: string, detail?: string): void;
      callsStatus(id: string): Promise<{ state: "pending" | "confirmed" | "failed"; txHash?: string; errorCode?: string }>;
    }
  ): Promise<{
    status: "ok" | "rejected" | "error";
    errorCode?: string;
    zkAddress?: string;
    spendingPublicKeyHex?: string;
    balances?: { token: string; spendableHex: string; totalHex: string }[];
    scanComplete?: boolean;
    scanPercent?: number;
    detail?: string;
    txHash?: string;
    batchCallId?: string;
  }>;
}

// loadRailgun loads the separately bundled Railgun engine from this origin.
function loadRailgun(): Promise<RailgunModule> {
  return new Promise((resolve, reject) => {
    const existing = (globalThis as { AccessLayerRailgun?: RailgunModule }).AccessLayerRailgun;
    if (existing) {
      resolve(existing);
      return;
    }
    const el = document.createElement("script");
    el.src = "/railgun.js";
    el.onload = () => {
      const mod = (globalThis as { AccessLayerRailgun?: RailgunModule }).AccessLayerRailgun;
      if (mod) resolve(mod);
      else reject(new Error("railgun module missing"));
    };
    el.onerror = () => reject(new Error("railgun module failed to load"));
    document.head.appendChild(el);
  });
}

interface SessionPayload {
  operationId: string;
  kind: "connect" | "switch" | "sign_tx" | "sign_call" | "send_batch" | "send_calls" | "request_grant" | "disable_grant" | "railgun";
  targetChainId?: number;
  targetChainHex?: string;
  targetChainName?: string;
  // The local test network's loopback address, only for a switch to 31337.
  localRpcUrl?: string;
  matchingCode: string;
  sessionToken: string;
  signTx?: SessionSignTx;
  signCall?: SessionSignCall;
  sendBatch?: SessionSendBatch;
  sendCalls?: SessionSendCalls;
  requestGrant?: SessionRequestGrant;
  disableGrant?: SessionDisableGrant;
  railgun?: SessionRailgun;
}

interface ResultBody {
  operationId: string;
  status:
    | "ok"
    | "rejected"
    | "unrecognized_chain"
    | "no_provider"
    | "atomic_unsupported"
    | "error";
  address?: string;
  chainIdHex?: string;
  providerName?: string;
  errorCode?: string;
  errorMessage?: string;
  txHash?: string;
  batchCallId?: string;
  rawGrantJson?: unknown;
  zkAddress?: string;
  spendingPublicKey?: string;
  balances?: { token: string; spendableHex: string; totalHex: string }[];
  scanComplete?: boolean;
  scanPercent?: number;
}

// The lead's text for a wallet without atomic batches on a send_calls batch.
const SEQUENTIAL_FALLBACK_TEXT =
  "Your wallet cannot send these together. They will go one at a time. If one fails, the ones before it stay done.";

// Strict typed RPC allow-list (DA-05 / DA-14):
// wallet_addEthereumChain, eth_sign, personal_sign, and arbitrary methods stay strictly banned.
const ALLOWED_RPC_METHODS = new Set<string>([
  "eth_requestAccounts",
  "eth_accounts",
  "eth_chainId",
  "wallet_switchEthereumChain",
  "eth_sendTransaction",
  "wallet_getCapabilities",
  "wallet_sendCalls",
  "wallet_getCallsStatus",
  "wallet_requestExecutionPermissions",
]);

const ERC20_TRANSFER_SELECTOR = "0xa9059cbb";
const ERC20_APPROVE_SELECTOR = "0x095ea7b3";
// Uniswap V2 Router02 swapExactTokensForETH(uint256,uint256,address[],address,uint256).
const V2_SELL_FOR_ETH_SELECTOR = "0x18cbafe5";
const ZERO_ADDRESS = "0x0000000000000000000000000000000000000000";
const MAX_UINT256 = (1n << 256n) - 1n;
const MIN_BATCH_CALLS = 2;
const MAX_BATCH_CALLS = 10;
const MAX_BATCH_POLLS = 60;
const BATCH_POLL_INTERVAL_MS = 1000;
// After wallet_sendCalls returned a batch ID, the wallet may send the batch at any time,
// so a later failure must never read as "nothing was sent".
const BATCH_STATUS_UNKNOWN_TEXT = "The wallet took the batch, but its status is unknown.";
const BATCH_STATUS_UNKNOWN_DETAIL = "Check the wallet's activity before you try again.";

function safeRequest(
  provider: EIP1193Provider,
  method: string,
  params?: unknown[]
): Promise<unknown> {
  if (!ALLOWED_RPC_METHODS.has(method)) {
    return Promise.reject(new Error(`RPC method not permitted: ${method}`));
  }
  return params === undefined
    ? provider.request({ method })
    : provider.request({ method, params });
}

function parseNumericCode(val: unknown): number | null {
  if (typeof val === "number" && Number.isSafeInteger(val)) {
    return val;
  }
  if (typeof val === "string" && /^-?\d+$/.test(val.trim())) {
    const parsed = Number.parseInt(val.trim(), 10);
    return Number.isSafeInteger(parsed) ? parsed : null;
  }
  return null;
}

function extractErrorCode(err: unknown): number | null {
  if (!err || typeof err !== "object") {
    return null;
  }
  const rec = err as Record<string, unknown>;
  const outer = parseNumericCode(rec.code);
  // MetaMask may wrap EIP-3326 4902 inside data.originalError.code or cause.code, but only
  // under the generic internal error -32603. Any other outer code (such as 4001) is authoritative.
  if (outer !== null && outer !== -32603) {
    return outer;
  }
  const data = rec.data as Record<string, unknown> | undefined;
  const orig = data?.originalError as Record<string, unknown> | undefined;
  const origCode = parseNumericCode(orig?.code);
  if (origCode !== null) {
    return origCode;
  }
  const cause = rec.cause as Record<string, unknown> | undefined;
  const causeCode = parseNumericCode(cause?.code);
  if (causeCode !== null) {
    return causeCode;
  }
  return outer;
}

function parseChainHex(raw: string): number | null {
  if (!/^0x(?:0|[1-9a-f][0-9a-f]{0,12})$/i.test(raw)) {
    return null;
  }
  const parsed = Number.parseInt(raw.slice(2), 16);
  return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : null;
}

function normalizeAddress(raw: unknown): string | null {
  if (typeof raw !== "string" || !/^0x[0-9a-fA-F]{40}$/.test(raw)) {
    return null;
  }
  return raw.toLowerCase();
}

function isTxHashHex(raw: unknown): raw is string {
  return (
    typeof raw === "string" &&
    /^0x[0-9a-fA-F]{64}$/.test(raw) &&
    !/^0x0{64}$/i.test(raw)
  );
}

function parseHexUint256(raw: unknown): bigint | null {
  if (typeof raw !== "string" || !/^0x(?:0|[1-9a-fA-F][0-9a-fA-F]{0,63})$/.test(raw)) {
    return null;
  }
  try {
    const v = BigInt(raw);
    return v >= 0n && v <= MAX_UINT256 ? v : null;
  } catch {
    return null;
  }
}

function parseDecimalUint256(raw: unknown): bigint | null {
  if (typeof raw !== "string" || !/^(?:0|[1-9][0-9]{0,77})$/.test(raw)) {
    return null;
  }
  try {
    const v = BigInt(raw);
    return v >= 0n && v <= MAX_UINT256 ? v : null;
  } catch {
    return null;
  }
}

// Independent plain-TypeScript decoder for canonical 68-byte ERC-20 transfer(address,uint256)
// calldata (DA-05: zero viem).
function decodeERC20Transfer(
  dataHex: unknown
): { recipient: string; amount: bigint } | null {
  if (typeof dataHex !== "string" || !/^0x[0-9a-fA-F]{136}$/.test(dataHex)) {
    return null;
  }
  const lower = dataHex.toLowerCase();
  if (lower.slice(0, 10) !== ERC20_TRANSFER_SELECTOR) {
    return null;
  }
  // 12 high padding bytes of the 32-byte address word must be zero.
  if (lower.slice(10, 34) !== "000000000000000000000000") {
    return null;
  }
  const recipient = "0x" + lower.slice(34, 74);
  if (recipient === ZERO_ADDRESS) {
    return null;
  }
  try {
    const amount = BigInt("0x" + lower.slice(74, 138));
    if (amount <= 0n || amount > MAX_UINT256) {
      return null;
    }
    return { recipient, amount };
  } catch {
    return null;
  }
}

// Independent plain-TypeScript decoders for an exact router approval and a
// Uniswap V3 SwapRouter02 fill (DA-84). They share no code with Go.
const APPROVE_SELECTOR = "0x095ea7b3";
const APPROVAL_CAP = 1n << 128n;
const V2_ROUTER = "0xee567fe1712faf6149d80da1e6934e354124cfe3";
const SEPOLIA_WETH = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
const MULTICALL_SELECTOR = "5ae401dc";
const EXACT_INPUT_SINGLE_SELECTOR = "04e45aaf";
const UNWRAP_WETH9_SELECTOR = "49404b7c";
const REFUND_ETH_SELECTOR = "12210e8a";
const ROUTER_SELF = "0x0000000000000000000000000000000000000002";

function wordUint(hex: string): bigint {
  return BigInt("0x" + hex);
}

function wordAddress(hex: string): string | null {
  return hex.slice(0, 24) === "000000000000000000000000" ? "0x" + hex.slice(24) : null;
}

function decodeApprove(dataHex: unknown): { spender: string; amount: bigint } | null {
  if (typeof dataHex !== "string" || !/^0x[0-9a-fA-F]{136}$/.test(dataHex)) {
    return null;
  }
  const lower = dataHex.toLowerCase();
  if (lower.slice(0, 10) !== APPROVE_SELECTOR) {
    return null;
  }
  const spender = wordAddress(lower.slice(10, 74));
  if (!spender || spender === ZERO_ADDRESS) {
    return null;
  }
  const amount = wordUint(lower.slice(74, 138));
  if (amount >= APPROVAL_CAP) {
    return null;
  }
  return { spender, amount };
}

interface V3Fill {
  tokenIn: string;
  tokenOut: string;
  recipient: string;
  amountIn: bigint;
  minOut: bigint;
  refundETH: boolean;
  unwrap: boolean;
}

function decodeV3Fill(dataHex: unknown): V3Fill | null {
  if (typeof dataHex !== "string" || !/^0x(?:[0-9a-fA-F]{2})+$/.test(dataHex)) {
    return null;
  }
  const h = dataHex.toLowerCase().slice(2);
  if (h.slice(0, 8) !== MULTICALL_SELECTOR) {
    return null;
  }
  const body = h.slice(8);
  const word = (i: number): string => body.slice(i * 64, (i + 1) * 64);
  if (body.length < 3 * 64 || wordUint(word(0)) === 0n || wordUint(word(1)) !== 64n) {
    return null;
  }
  const n = Number(wordUint(word(2)));
  if (n < 1 || n > 2) {
    return null;
  }
  // Elements start after the length word; offsets are relative to that point.
  const base = 3 * 64;
  let cursor = n * 64;
  const elems: string[] = [];
  for (let i = 0; i < n; i++) {
    const off = wordUint(body.slice(base + i * 64, base + (i + 1) * 64));
    if (off !== BigInt(cursor / 2)) {
      return null;
    }
    const len = Number(wordUint(body.slice(base + cursor, base + cursor + 64)));
    const start = base + cursor + 64;
    const end = start + len * 2;
    const padded = start + Math.ceil(len / 32) * 64;
    if (body.length < padded || !/^0*$/.test(body.slice(end, padded))) {
      return null;
    }
    elems.push(body.slice(start, end));
    cursor = padded - base;
  }
  if (body.length !== base + cursor) {
    return null;
  }
  const s = elems[0];
  if (s === undefined || s.length !== 8 + 7 * 64 || s.slice(0, 8) !== EXACT_INPUT_SINGLE_SELECTOR) {
    return null;
  }
  const sw = (i: number): string => s.slice(8 + i * 64, 8 + (i + 1) * 64);
  const tokenIn = wordAddress(sw(0));
  const tokenOut = wordAddress(sw(1));
  let recipient = wordAddress(sw(3));
  const amountIn = wordUint(sw(4));
  const minOut = wordUint(sw(5));
  if (!tokenIn || !tokenOut || !recipient || tokenIn === tokenOut || amountIn === 0n || minOut === 0n) {
    return null;
  }
  let refundETH = false;
  let unwrap = false;
  if (n === 2) {
    const t = elems[1];
    if (t === undefined) {
      return null;
    }
    if (t === REFUND_ETH_SELECTOR) {
      refundETH = true;
    } else if (t.length === 8 + 2 * 64 && t.slice(0, 8) === UNWRAP_WETH9_SELECTOR) {
      const to = wordAddress(t.slice(8 + 64));
      if (!to || recipient !== ROUTER_SELF || wordUint(t.slice(8, 72)) !== minOut) {
        return null;
      }
      unwrap = true;
      recipient = to;
    } else {
      return null;
    }
  }
  if (recipient === ZERO_ADDRESS || recipient === ROUTER_SELF) {
    return null;
  }
  return { tokenIn, tokenOut, recipient, amountIn, minOut, refundETH, unwrap };
}

// The pinned Uniswap V3 SwapRouter02 of Sepolia, the only trading venue (DA-84). A trade and
// its approval, including an order's standing allowance (DA-104), may name only this router.
const TRADE_ROUTER = "0x3bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e";

function isValidDecimals(decimals: unknown): decimals is number {
  return typeof decimals === "number" && Number.isInteger(decimals) && decimals >= 0 && decimals <= 36;
}

function verifyTradeCall(fromNorm: string, toNorm: string, call: SessionCall): boolean {
  const summary = call.summary;
  const token = normalizeAddress(summary.token);
  const spender = normalizeAddress(summary.spender);
  const amount = parseDecimalUint256(summary.amount);
  const valueWei = parseHexUint256(call.valueHex);
  if (!token || !spender || spender !== TRADE_ROUTER || spender === fromNorm || amount === null || amount <= 0n || valueWei === null) {
    return false;
  }
  if (summary.kind === "approve") {
    const d = decodeApprove(call.dataHex);
    return (
      summary.asset.toUpperCase() !== "ETH" &&
      isValidDecimals(summary.decimals) &&
      toNorm === token &&
      valueWei === 0n &&
      d !== null &&
      d.spender === spender &&
      d.amount === amount
    );
  }
  const recipient = normalizeAddress(summary.recipient);
  const tokenOut = normalizeAddress(summary.tokenOut);
  const minOut = parseDecimalUint256(summary.minOut);
  const assetOut = (summary.assetOut ?? "").toUpperCase();
  const ethIn = summary.asset.toUpperCase() === "ETH";
  const ethOut = assetOut === "ETH";
  const f = decodeV3Fill(call.dataHex);
  return (
    f !== null &&
    recipient === fromNorm &&
    toNorm === spender &&
    !!tokenOut &&
    minOut !== null &&
    !(ethIn && ethOut) &&
    f.tokenIn === token &&
    f.tokenOut === tokenOut &&
    f.recipient === fromNorm &&
    f.amountIn === amount &&
    f.minOut === minOut &&
    f.refundETH === ethIn &&
    f.unwrap === ethOut &&
    valueWei === (ethIn ? amount : 0n)
  );
}

// Independently decodes ETH or 68-byte ERC-20 transfer calldata and verifies exact
// parity against Go's reviewed CallSummary before touching any wallet RPC.
let payloadFailureCheck = "";

function failPayloadCheck(kind: string, check: string): false {
  payloadFailureCheck = `${kind}_${check}`;
  console.error(`Wallet payload check failed: ${payloadFailureCheck}`);
  return false;
}

function payloadMismatchErrorCode(): string {
  return payloadFailureCheck
    ? `payload_mismatch_${payloadFailureCheck}`
    : "payload_summary_mismatch";
}

function verifyV3Liquidity(call: SessionCall, owner: string, chain?: number): boolean {
  const summary = call.summary;
  const nfpm = "0x1238536071e1c677a632429e3655c799b22cda52";
  const usdc = "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238";
  const weth = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
  const target = normalizeAddress(call.to);
  if (chain !== 11155111 || parseHexUint256(call.valueHex) !== 0n ||
      call.dataHex.toLowerCase() !== summary.lpData || !/^0x[0-9a-f]+$/i.test(call.dataHex)) return false;
  const data = call.dataHex.toLowerCase().slice(2);
  const word = (i: number) => data.slice(8 + i * 64, 8 + (i + 1) * 64);
  const number = (i: number) => wordUint(word(i));
  const shape = (selector: string, words: number) => data.startsWith(selector) && data.length === 8 + words * 64;
  const address = (value: string) => "0".repeat(24) + value.slice(2);
  const now = BigInt(Math.floor(Date.now() / 1000));
  const deadline = (value: bigint) => value > now && value <= now + 600n;
  const collect = (d: string) => d.length === 264 && d.startsWith("fc6f7865") &&
    wordUint(d.slice(8, 72)) > 0n && d.slice(72, 136) === address(owner) &&
    d.slice(136) === ("0".repeat(32) + "f".repeat(32)).repeat(2);
  if (summary.kind === "lp_approve") {
    const amount = parseDecimalUint256(summary.amount);
    const tokenOK = (target === usdc && summary.asset === "USDC" && summary.decimals === 6) ||
      (target === weth && summary.asset === "WETH" && summary.decimals === 18);
    return tokenOK && shape("095ea7b3", 2) &&
      word(0) === address(nfpm) && amount !== null && amount > 0n && amount < APPROVAL_CAP && number(1) === amount;
  }
  if (target !== nfpm || normalizeAddress(summary.recipient) !== owner) return false;
  switch (summary.kind) {
    case "lp_mint": {
      if (!shape("88316456", 11)) return false;
      const spacing = new Map([[100n, 1n], [500n, 10n], [3000n, 60n], [10000n, 200n]]).get(number(2));
      const lo = BigInt.asIntN(256, number(3)), hi = BigInt.asIntN(256, number(4));
      return word(0) === address(usdc) && word(1) === address(weth) && spacing !== undefined &&
        lo >= -887272n && hi <= 887272n && lo < hi && lo % spacing === 0n && hi % spacing === 0n &&
        (number(7) > 0n || number(8) > 0n) && number(7) <= number(5) && number(8) <= number(6) &&
        word(9) === address(owner) && deadline(number(10));
    }
    case "lp_increase": {
      const summaryID = parseDecimalUint256(summary.amount);
      return shape("219f5d17", 6) && summaryID !== null && number(0) > 0n && number(0) === summaryID &&
        (number(3) > 0n || number(4) > 0n) && number(3) <= number(1) && number(4) <= number(2) && deadline(number(5));
    }
    case "lp_collect": {
      const summaryID = parseDecimalUint256(summary.amount);
      return collect(data) && summaryID !== null && number(0) === summaryID;
    }
    case "lp_burn": {
      const summaryID = parseDecimalUint256(summary.amount);
      return shape("42966c68", 1) && summaryID !== null && number(0) > 0n && number(0) === summaryID;
    }
    case "lp_decrease": {
      const summaryID = parseDecimalUint256(summary.amount);
      if (summaryID === null || !shape("ac9650d8", 17) || number(0) !== 32n || number(1) !== 2n || number(2) !== 64n ||
          number(3) !== 288n || number(4) !== 164n || number(11) !== 132n) return false;
      const d = data.slice(328, 656), c = data.slice(776, 1040);
      const liquidity = wordUint(d.slice(72, 136));
      return d.startsWith("0c49ccbe") && wordUint(d.slice(8, 72)) === summaryID && d.slice(8, 72) === c.slice(8, 72) &&
        liquidity > 0n && liquidity < (1n << 128n) && /[1-9a-f]/.test(d.slice(136, 264)) &&
        deadline(wordUint(d.slice(264, 328))) && collect(c) &&
        /^0+$/.test(data.slice(656, 712)) && /^0+$/.test(data.slice(1040));
    }
    default: return false;
  }
}

export function verifyCallAgainstSummary(fromHex: string, call: SessionCall, chain?: number): boolean {
  payloadFailureCheck = "";
  const fromNorm = normalizeAddress(fromHex);
  const toNorm = normalizeAddress(call.to);
  const summary = call.summary;
  if (!fromNorm || !toNorm || fromNorm === ZERO_ADDRESS || toNorm === ZERO_ADDRESS || !summary) {
    return false;
  }
  if (summary.kind.startsWith("lp_")) return verifyV3Liquidity(call, fromNorm, chain);
  if (summary.kind.startsWith("morpho_")) return verifyMorpho(call, fromNorm, chain);
  if (summary.kind === "weth_wrap") {
    const weth = "0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
    const expected = parseDecimalUint256(summary.amount);
    const valueWei = parseHexUint256(call.valueHex);
    const ok = toNorm === weth && chain === 11155111 && expected !== null && valueWei === expected &&
      call.dataHex.toLowerCase() === "0xd0e30db0" && summary.asset === "WETH";
    return ok ? true : failPayloadCheck("weth_wrap", "call");
  }
  // An account upgrade call (EIP-7702 through an EIP-5792 atomic batch): it goes to the
  // signer's own account with no value and no data, so it moves nothing. The wallet asks
  // the user to switch to a smart account before it sends the batch.
  if (summary.kind === "upgrade") {
    const ok = toNorm === fromNorm && normalizeAddress(summary.recipient) === fromNorm &&
      parseHexUint256(call.valueHex) === 0n && (call.dataHex === "" || call.dataHex === "0x") && summary.amount === "0";
    return ok ? true : failPayloadCheck("upgrade", "call");
  }
  if (summary.kind === "gmx_cancel") {
    const h=call.dataHex.toLowerCase().slice(2);
    const checks: Record<string, boolean> = {
      target_chain: chain === 421614,
      exchange_router: toNorm === "0x3fb6d5429612588510341ea60aacc282db264295",
      zero_value: call.valueHex === "0x0",
      calldata_length: h.length === 72,
      selector: h.slice(0, 8) === "7489ec23",
      order_key: summary.amount === h.slice(8),
      recipient: normalizeAddress(summary.recipient) === fromNorm,
    };
    const failed = Object.entries(checks).find(([, ok]) => !ok);
    return failed ? failPayloadCheck("gmx_cancel", failed[0]) : true;
  }
  if (summary.kind === "gmx_order") {
    const h=call.dataHex.toLowerCase().slice(2), value=parseHexUint256(call.valueHex), amount=parseDecimalUint256(summary.amount), size=parseDecimalUint256(summary.sizeUsd), trigger=parseDecimalUint256(summary.trigger), acceptable=parseDecimalUint256(summary.acceptable), fee=parseDecimalUint256(summary.executionFee);
    const headerChecks: Record<string, boolean> = {
      target_chain: chain === 421614,
      exchange_router: toNorm === "0x3fb6d5429612588510341ea60aacc282db264295",
      multicall_selector: h.slice(0, 8) === "ac9650d8",
      transaction_value: value !== null,
      summary_collateral: amount !== null,
      summary_size: size !== null,
      summary_trigger: trigger !== null,
      summary_acceptable_price: acceptable !== null,
      summary_execution_fee: fee !== null,
    };
    const failedHeader = Object.entries(headerChecks).find(([, ok]) => !ok);
    if (failedHeader) return failPayloadCheck("gmx_order", failedHeader[0]);
    if (value === null || amount === null || size === null || trigger === null || acceptable === null || fee === null) return false;
    const body=h.slice(8), word=(s:string,o:number)=>s.slice(o*2,(o+32)*2), uint=(s:string,o:number)=>wordUint(word(s,o));
    const root=Number(uint(body,0)), n=Number(uint(body,root));if(n!==2)return failPayloadCheck("gmx_order", "multicall_length");const base=root+32, parts:string[]=[];
    for(let i=0;i<2;i++){const off=Number(uint(body,root+32+i*32)),start=base+off,len=Number(uint(body,start));parts.push(body.slice((start+32)*2,(start+32+len)*2));}
    const send=parts[0],create=parts[1];if(!send)return failPayloadCheck("gmx_order", "send_wnt_missing");if(!create)return failPayloadCheck("gmx_order", "create_order_missing");
    const callChecks: Record<string, boolean> = {
      send_wnt_length: send.length === 136,
      send_wnt_selector: send.slice(0, 8) === "7d39aaf1",
      order_vault: wordAddress(send.slice(8, 72)) === "0x1b8ac606de71686fd2a1aedecb6e0efba28909a2",
      send_wnt_amount: wordUint(send.slice(72, 136)) === value,
      create_order_selector: create.slice(0, 8) === "f59c48eb",
    };
    const failedCall = Object.entries(callChecks).find(([, ok]) => !ok);
    if (failedCall) return failPayloadCheck("gmx_order", failedCall[0]);
    const a=create.slice(8),tuple=Number(uint(a,0)),addrOff=Number(uint(a,tuple)),addrBase=tuple+addrOff,addr=(i:number)=>wordAddress(word(a,addrBase+i*32));
    const kind=Number(uint(a,tuple+9*32)),isLong=uint(a,tuple+11*32)===1n,unwrap=uint(a,tuple+12*32)===1n;
    const checks: Record<string, boolean>={receiver:addr(0)===fromNorm,cancellation_receiver:addr(1)===fromNorm,callback_contract:addr(2)===ZERO_ADDRESS,ui_fee_receiver:addr(3)===ZERO_ADDRESS,market:addr(4)===normalizeAddress(summary.market),collateral_token:addr(5)==="0x980b62da83eff3d4576c647993b0c1d7faf17c73",swap_path_offset:uint(a,addrBase+6*32)===224n,swap_path_length:uint(a,addrBase+224)===0n,size_delta_usd:uint(a,tuple+32)===size,collateral_amount:uint(a,tuple+64)===amount,trigger_price:uint(a,tuple+96)===trigger,acceptable_price:uint(a,tuple+128)===acceptable,execution_fee:uint(a,tuple+160)===fee,callback_gas_limit:uint(a,tuple+192)===0n,min_output_amount:uint(a,tuple+224)===0n,valid_from_time:uint(a,tuple+256)===0n,order_type:kind===(summary.orderType??-1),decrease_swap_type:uint(a,tuple+10*32)===0n,is_long:isLong===(summary.side==="long"),unwrap_native:unwrap===(kind!==2),auto_cancel:uint(a,tuple+13*32)===0n,referral_code:uint(a,tuple+14*32)===0n,data_list:uint(a,tuple+Number(uint(a,tuple+15*32)))===0n,total_value:value===amount+fee};
    const failed = Object.entries(checks).find(([, ok]) => !ok);
    return failed ? failPayloadCheck("gmx_order", failed[0]) : true;
  }
  if (summary.kind === "cctp_approve") {
    const d = decodeApprove(call.dataHex), amount = parseDecimalUint256(summary.amount);
    return chain === 11155111 && toNorm === "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238" && call.valueHex === "0x0" && d !== null &&
      amount !== null && amount > 0n &&
      d.spender === "0x8fe6b999dc680ccfdd5bf7eb0974218be2542daa" && d.amount === amount && summary.asset === "USDC" && summary.decimals === 6 &&
      normalizeAddress(summary.token) === toNorm && normalizeAddress(summary.spender) === d.spender && normalizeAddress(summary.recipient) === fromNorm;
  }
  if (summary.kind === "cctp_burn") {
    const h=call.dataHex.toLowerCase().slice(2), amount=parseDecimalUint256(summary.amount), maxFee=parseDecimalUint256(summary.maxFee);
    if(chain!==11155111||toNorm!=="0x8fe6b999dc680ccfdd5bf7eb0974218be2542daa"||call.valueHex!=="0x0"||h.length!==8+10*64||h.slice(0,8)!=="779b432d"||amount===null||maxFee===null)return false;
    const w=(i:number)=>h.slice(8+i*64,8+(i+1)*64),u=(i:number)=>wordUint(w(i));
    return u(0)===amount&&u(1)===BigInt(summary.domain??0)&&wordAddress(w(2))===fromNorm&&wordAddress(w(3))==="0x1c7d4b196cb0c7b01d743fbc6116a902379c7238"&&u(4)===0n&&u(5)===maxFee&&u(6)===BigInt(summary.finality??0)&&u(7)===256n&&u(8)===32n&&w(9)==="636374702d666f72776172640000000000000000000000000000000000000000"&&
      [2,3,6].includes(summary.domain??0)&&[1000,2000].includes(summary.finality??0)&&maxFee<amount&&summary.asset==="USDC"&&summary.decimals===6&&normalizeAddress(summary.recipient)===fromNorm;
  }
  if (summary.kind === "bridge_deposit") {
    const bridges: Record<string, string> = {
      "Base Sepolia": "0xfd0bf71f60660e2f608ed56e1659c450eb113120",
      "OP Sepolia": "0xfbb0621e0b23b5478b630bd55a5f21f67730b0f1",
      "Arbitrum Sepolia": "0xaae29b0366299461418f5324a79afc425be5ae21",
    };
    const amount = parseDecimalUint256(summary.amount);
    const value = parseHexUint256(call.valueHex);
    const ownerWord = fromNorm.slice(2).padStart(64, "0");
    const input = call.dataHex.toLowerCase();
    if (summary.destination === "Arbitrum Sepolia") {
      const h=input.slice(2);if(chain!==11155111||toNorm!==bridges["Arbitrum Sepolia"]||h.length!==8+9*64||h.slice(0,8)!=="6e6e8a6a"||amount===null||value===null)return false;
      const w=(i:number)=>h.slice(8+i*64,8+(i+1)*64),same=(i:number)=>wordAddress(w(i))===fromNorm;
      const l2=wordUint(w(1)),submission=wordUint(w(2)),gas=wordUint(w(5)),gasPrice=wordUint(w(6));
      return same(0)&&same(3)&&same(4)&&l2===amount&&submission>0n&&gas===100000n&&gasPrice>0n&&gasPrice<=1000000000n&&wordUint(w(7))===256n&&wordUint(w(8))===0n&&value===amount+submission+gas*gasPrice&&summary.asset==="ETH"&&summary.decimals===18&&normalizeAddress(summary.recipient)===fromNorm;
    }
    const expected = "0x9a2ac6d5" + ownerWord + (200000n).toString(16).padStart(64,"0") +
      (96n).toString(16).padStart(64,"0") + "0".repeat(64);
    return chain === 11155111 && bridges[summary.destination ?? ""] === toNorm && amount !== null && amount > 0n &&
      value === amount && summary.asset === "ETH" && summary.decimals === 18 &&
      normalizeAddress(summary.recipient) === fromNorm && input === expected;
  }
  if (summary.kind === "flash_deploy") {
    const input = call.dataHex.toLowerCase();
    const ownerWord = fromNorm.slice(2).padStart(64,"0");
    return (chain === 11155111 || chain === 31337) && toNorm === "0x4e59b44847b379578588920ca78fbf26c0b4956c" && call.valueHex === "0x0" &&
      summary.asset === "FLASH" && summary.amount === "0" && normalizeAddress(summary.recipient) === fromNorm &&
      normalizeAddress(summary.receiver) !== null && input.length === 2 + 64 + FLASH_INIT_HEX_LENGTH + 64 && input.slice(2,66) === ownerWord && input.slice(-64) === ownerWord;
  }
  if (summary.kind === "flash_arb") {
    const h = call.dataHex.toLowerCase().slice(2);
    if ((chain !== 11155111 && chain !== 31337) || call.valueHex !== "0x0" || h.length !== 8 + 9*64 || h.slice(0,8) !== "0ba90a59" ||
        normalizeAddress(summary.receiver) !== toNorm || normalizeAddress(summary.recipient) !== fromNorm) return false;
    const w=(i:number)=>h.slice(8+i*64,8+(i+1)*64), u=(i:number)=>wordUint(w(i));
    const addr=wordAddress(w(2)), source=u(0), loan=Number(u(1)), buy=Number(u(4)), sell=Number(u(5));
    const fees=[100,500,3000,10000], amount=u(3), minMid=u(6), minProfit=u(7);
    const token=normalizeAddress(summary.token), usdc="0x1c7d4b196cb0c7b01d743fbc6116a902379c7238", weth="0xfff9976782d46cc05630d1f6ebab18b2324d6b14";
    // Only a Uniswap V3 pool lends (source 1); the receiver's Balancer path is never signed.
    return source===1n && addr!==null && (addr===usdc||addr===weth) && token===addr && amount>0n && minMid>0n && minProfit>0n &&
      fees.includes(buy)&&fees.includes(sell)&&buy!==sell&&fees.includes(loan)&&loan!==buy&&loan!==sell&&
      summary.source==="uniswap"&&summary.loanFee===loan&&summary.buyFee===buy&&summary.sellFee===sell&&
      summary.amount===amount.toString()&&summary.minProfit===minProfit.toString()&&summary.asset===(addr===usdc?"USDC":"WETH")&&summary.decimals===(addr===usdc?6:18);
  }
  if (summary.kind.startsWith("stake_")) {
    // The page's own pinned copy of Lido on Ethereum Sepolia (DA-86).
    const steth = "0x3e3fe7dbc6b4c189e7128855dd526361c49b40af";
    const wsteth = "0xb82381a3fbd3fafa77b3a7be693342618240067b";
    const amount = parseDecimalUint256(summary.amount);
    const value = parseHexUint256(call.valueHex);
    if (chain !== 11155111 || amount === null || amount <= 0n || value === null || summary.decimals !== 18 ||
        normalizeAddress(summary.token) !== steth || normalizeAddress(summary.spender) !== wsteth ||
        normalizeAddress(summary.recipient) !== fromNorm) return false;
    const units = amount.toString(16).padStart(64, "0");
    const input = (call.dataHex ?? "").toLowerCase();
    switch (summary.kind) {
      case "stake_submit":
        return toNorm === steth && summary.asset === "ETH" && value === amount && input === "0xa1903eab" + "0".repeat(64);
      case "stake_approve":
        return toNorm === steth && summary.asset === "stETH" && value === 0n && amount < APPROVAL_CAP &&
          input === "0x095ea7b3" + wsteth.slice(2).padStart(64, "0") + units;
      case "stake_wrap":
        return toNorm === wsteth && summary.asset === "stETH" && value === 0n && input === "0xea598cb0" + units;
      case "stake_unwrap":
        return toNorm === wsteth && summary.asset === "wstETH" && value === 0n && input === "0xde0e9a3e" + units;
      default:
        return false;
    }
  }
  if (summary.kind.startsWith("lend_")) {
    // The page's own pinned copy of the Aave V3 Sepolia allowlist (DA-85).
    const pool = "0x6ae43d3271ff6888e7fc43fd7321a503ff738951";
    const reserves: Record<string, { token: string; decimals: number }> = {
      USDC: { token: "0x94a9d9ac8a22534e3faca9f4e7f2e2cf85d5e4c8", decimals: 6 },
      WETH: { token: "0xc558dbdd856501fcd9aaf1e62eae57a9f0629a3c", decimals: 18 },
      LINK: { token: "0xf8fb3713d459d7c1018bd0a49d19b4c44290ebe5", decimals: 18 },
    };
    const reserve = Object.prototype.hasOwnProperty.call(reserves, summary.asset) ? reserves[summary.asset] : undefined;
    if (reserve === undefined) return false;
    const token = reserve.token;
    const amount = parseDecimalUint256(summary.amount);
    if (chain !== 11155111 || amount === null || amount <= 0n || amount === (1n << 256n)-1n ||
        summary.decimals !== reserve.decimals || normalizeAddress(summary.token) !== token ||
        normalizeAddress(summary.recipient) !== fromNorm || normalizeAddress(summary.spender) !== pool || call.valueHex !== "0x0") return false;
    const word = (a: string) => a.slice(2).padStart(64, "0");
    const units = amount.toString(16).padStart(64, "0");
    const fields = word(token) + units + word(fromNorm);
    const input = call.dataHex.toLowerCase();
    if (summary.kind === "lend_approve") return toNorm === token && amount < APPROVAL_CAP && input === "0x095ea7b3" + word(pool) + units;
    if (summary.kind === "lend_supply") return toNorm === pool && input === "0x617ba037" + fields + "0".repeat(64);
    return summary.kind === "lend_withdraw" && toNorm === pool && input === "0x69328dec" + fields;
  }
  // A trade approval names its router as spender; a token sale's approval names it as
  // recipient and is checked below.
  if (summary.kind === "trade" || (summary.kind === "approve" && summary.spender)) {
    return verifyTradeCall(fromNorm, toNorm, call);
  }
  const recipientNorm = normalizeAddress(summary.recipient);
  const expectedAmount = parseDecimalUint256(summary.amount);
  const valueWei = parseHexUint256(call.valueHex);
  if (
    !recipientNorm ||
    recipientNorm === ZERO_ADDRESS ||
    recipientNorm === fromNorm ||
    expectedAmount === null ||
    expectedAmount <= 0n ||
    valueWei === null
  ) {
    return false;
  }

  if (summary.kind === "eth") {
    if (summary.asset.toUpperCase() !== "ETH" || summary.token || summary.decimals !== 18) {
      return false;
    }
    const dataNorm = (call.dataHex ?? "").toLowerCase();
    if (dataNorm !== "" && dataNorm !== "0x") {
      return false;
    }
    return toNorm === recipientNorm && valueWei === expectedAmount;
  }

  if (summary.kind === "erc20") {
    const tokenNorm = normalizeAddress(summary.token);
    if (
      !tokenNorm ||
      tokenNorm === ZERO_ADDRESS ||
      tokenNorm === recipientNorm ||
      summary.asset.toUpperCase() === "ETH" ||
      !isValidDecimals(summary.decimals)
    ) {
      return false;
    }
    if (toNorm !== tokenNorm || valueWei !== 0n) {
      return false;
    }
    const decoded = decodeERC20Transfer(call.dataHex);
    if (!decoded) {
      return false;
    }
    return decoded.recipient === recipientNorm && decoded.amount === expectedAmount;
  }

  // A sale of ETH through the pinned Sepolia Uniswap V2 router: swapExactETHForTokens.
  if (summary.kind === "swap") {
    const tokenNorm = normalizeAddress(summary.token);
    const data = (call.dataHex ?? "").toLowerCase();
    if (
      chain !== 11155111 ||
      summary.asset.toUpperCase() !== "ETH" ||
      summary.decimals !== 18 ||
      !tokenNorm ||
      tokenNorm === ZERO_ADDRESS ||
      tokenNorm === recipientNorm ||
      tokenNorm === SEPOLIA_WETH ||
      recipientNorm !== V2_ROUTER ||
      toNorm !== V2_ROUTER ||
      valueWei !== expectedAmount ||
      !/^0x[0-9a-f]{456}$/.test(data) ||
      data.slice(0, 10) !== "0x7ff36ab5"
    ) {
      return false;
    }
    const w = (i: number) => data.slice(10 + i * 64, 10 + (i + 1) * 64);
    return (
      wordUint(w(0)) > 0n &&
      wordUint(w(1)) === 128n &&
      wordAddress(w(2)) === fromNorm &&
      w(3).slice(0, 48) === "0".repeat(48) &&
      wordUint(w(3)) > 0n &&
      wordUint(w(4)) === 2n &&
      wordAddress(w(5)) === SEPOLIA_WETH &&
      wordAddress(w(6)) === tokenNorm
    );
  }

  // Half of a token sale (batch only, checked as a pair by verifySalePair):
  // approve(router, amount) on the token, or the pinned V2 router selling exactly amount.
  if (summary.kind === "approve" || summary.kind === "sell") {
    const tokenNorm = normalizeAddress(summary.token);
    if (
      chain !== 11155111 ||
      !tokenNorm ||
      tokenNorm === ZERO_ADDRESS ||
      tokenNorm === recipientNorm ||
      tokenNorm === SEPOLIA_WETH ||
      recipientNorm !== V2_ROUTER ||
      summary.asset.toUpperCase() === "ETH" ||
      !isValidDecimals(summary.decimals) ||
      valueWei !== 0n
    ) {
      return false;
    }
    const data = (call.dataHex ?? "").toLowerCase();
    if (summary.kind === "approve") {
      if (
        toNorm !== tokenNorm ||
        expectedAmount >= APPROVAL_CAP ||
        !/^0x[0-9a-f]{136}$/.test(data) ||
        data.slice(0, 10) !== ERC20_APPROVE_SELECTOR ||
        data.slice(10, 34) !== "000000000000000000000000"
      ) {
        return false;
      }
      return "0x" + data.slice(34, 74) === recipientNorm && BigInt("0x" + data.slice(74, 138)) === expectedAmount;
    }
    if (
      toNorm !== recipientNorm ||
      !/^0x[0-9a-f]{520}$/.test(data) ||
      data.slice(0, 10) !== V2_SELL_FOR_ETH_SELECTOR
    ) {
      return false;
    }
    const w = (i: number) => data.slice(10 + i * 64, 10 + (i + 1) * 64);
    return (
      wordUint(w(0)) === expectedAmount &&
      wordUint(w(1)) > 0n &&
      wordUint(w(2)) === 160n &&
      wordAddress(w(3)) === fromNorm &&
      w(4).slice(0, 48) === "0".repeat(48) &&
      wordUint(w(4)) > 0n &&
      wordUint(w(5)) === 2n &&
      wordAddress(w(6)) === tokenNorm &&
      wordAddress(w(7)) === SEPOLIA_WETH
    );
  }

  return false;
}

// Formats an unsigned base-unit decimal string in token units, trimming
// trailing zeros. Used only for values the page has already decoded and
// matched against the reviewed summary.
function formatTokenUnits(base: bigint, decimals: number): string {
  if (decimals <= 0 || decimals > 36) {
    return base.toString();
  }
  const padded = base.toString().padStart(decimals + 1, "0");
  const whole = padded.slice(0, padded.length - decimals);
  const frac = padded.slice(padded.length - decimals).replace(/0+$/, "");
  return frac.length > 0 ? `${whole}.${frac}` : whole;
}

function feePercent(fee: number): string {
  return `${Number((fee / 10000).toFixed(2))}%`;
}

// describeTransferSummary verifies a plain ETH or ERC-20 transfer call against
// its summary and builds the #op-meta text strictly from the verified amount,
// asset, recipient, and network (H-SURV-10).
export function describeTransferSummary(
  fromHex: string,
  call: SessionCall,
  targetChainName?: string,
  chain?: number,
): string | null {
  const summary = call.summary;
  if (!summary || (summary.kind !== "eth" && summary.kind !== "erc20")) {
    return null;
  }
  if (!verifyCallAgainstSummary(fromHex, call, chain)) {
    return null;
  }
  const amountBase = parseDecimalUint256(summary.amount);
  if (amountBase === null || !isValidDecimals(summary.decimals)) {
    return null;
  }
  const formatted = formatTokenUnits(amountBase, summary.decimals);
  return `Requested action: Sign ${formatted} ${summary.asset} transfer to ${summary.recipient} on ${targetChainName ?? "configured chain"}`;
}

// describeSignTx returns the sentence shown in #op-meta for a single sign_tx
// session. It first re-runs the full calldata/summary verification, then
// builds the text only from the decoded fields. A null means the page must
// refuse: the payload did not match the reviewed summary, or the kind is not
// one this page understands.
function describeSignTx(fromHex: string, call: SessionCall, chain?: number): string | null {
  const summary = call.summary;
  const signer = normalizeAddress(fromHex);
  if (!summary || !signer || !verifyCallAgainstSummary(fromHex, call, chain)) {
    return null;
  }
  const h = (call.dataHex ?? "").toLowerCase().slice(2);
  const word = (i: number): string => h.slice(8 + i * 64, 8 + (i + 1) * 64);
  switch (summary.kind) {
    case "flash_deploy": {
      // The CREATE2 derivation is enforced by the Go validator; the page
      // checks the pinned deployer, the exact length, and the signer word.
      const receiver = normalizeAddress(summary.receiver ?? "");
      if (!receiver || receiver === ZERO_ADDRESS) {
        return null;
      }
      return `Deploy your flash-loan receiver at ${receiver} (${chain === 31337 ? "local Anvil" : "Ethereum Sepolia"}).`;
    }
    case "flash_arb": {
      const source = Number(wordUint(word(0)));
      const loanFee = Number(wordUint(word(1)));
      const token = wordAddress(word(2)) === "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238" ? "USDC" : "WETH";
      const decimals = token === "USDC" ? 6 : 18;
      const amount = formatTokenUnits(wordUint(word(3)), decimals);
      const buy = feePercent(Number(wordUint(word(4))));
      const sell = feePercent(Number(wordUint(word(5))));
      const minProfit = formatTokenUnits(wordUint(word(7)), decimals);
      const lender = source === 0 ? "Balancer" : `Uniswap ${feePercent(loanFee)} pool`;
      return `Flash arbitrage: borrow ${amount} ${token} from ${lender}, buy on ${buy} pool, sell on ${sell} pool; minimum profit ${minProfit} ${token} to ${signer}.`;
    }
    case "bridge_deposit": {
      const amountBase = parseDecimalUint256(summary.amount);
      if (amountBase === null) {
        return null;
      }
      const destination = summary.destination ?? "";
      let text = `Bridge ${formatTokenUnits(amountBase, 18)} ETH from Ethereum Sepolia to ${destination}, to your same address ${signer}.`;
      if (destination === "Arbitrum Sepolia") {
        const value = parseHexUint256(call.valueHex);
        if (value === null || value < amountBase) {
          return null;
        }
        text += ` Includes up to ${formatTokenUnits(value - amountBase, 18)} ETH for Arbitrum fees, refunded to ${signer}.`;
      }
      return text;
    }
    case "lp_approve":
      return `Approve ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} for the Uniswap V3 position manager.`;
    case "lp_mint": return "Mint a Uniswap V3 WETH/USDC position to your wallet.";
    case "lp_increase": return `Add liquidity to Uniswap V3 position #${summary.amount}.`;
    case "lp_decrease": return `Remove liquidity from Uniswap V3 position #${summary.amount} and collect to your wallet.`;
    case "lp_collect": return `Collect owed tokens from Uniswap V3 position #${summary.amount} to your wallet.`;
    case "lp_burn": return `Close empty Uniswap V3 position #${summary.amount}.`;
    case "morpho_approve":
      return `Approve exactly ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} for Morpho.`;
    case "morpho_vault_deposit": return `Deposit ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} into a Morpho vault, shares to your wallet.`;
    case "morpho_vault_withdraw": return `Withdraw ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} from a Morpho vault to your wallet.`;
    case "morpho_vault_redeem": return `Withdraw everything from a Morpho vault to your wallet.`;
    case "morpho_supply": return `Lend ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} in a Morpho market, credited to your wallet.`;
    case "morpho_withdraw": return `Withdraw your lent ${summary.asset} from a Morpho market to your wallet.`;
    case "morpho_collateral_supply": return `Add ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} collateral to your Morpho position.`;
    case "morpho_collateral_withdraw": return `Take ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} collateral back from Morpho to your wallet.`;
    case "morpho_borrow": return `Borrow ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} from Morpho to your wallet.`;
    case "morpho_repay": return `Repay ${summary.asset} debt on your Morpho position.`;
    case "morpho_market_create": return "Create a Morpho Blue market (WETH collateral, the Chainlink ETH / USD oracle).";
    case "morpho_liquidate": return `Liquidate an unhealthy Morpho position: repay its ${summary.asset} debt and receive its WETH collateral.`;
    case "morpho_vault_create": return `Create your own Morpho vault for ${summary.asset}, owned by your wallet.`;
    case "morpho_approve_vault": return `Approve exactly ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} for your own Morpho vault (not on the pinned list).`;
    case "morpho_myvault_deposit": return `Deposit ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} into your own Morpho vault, shares to your wallet.`;
    case "morpho_myvault_withdraw": return `Withdraw ${formatTokenUnits(BigInt(summary.amount), summary.decimals)} ${summary.asset} from your own Morpho vault to your wallet.`;
    case "morpho_myvault_redeem": return "Withdraw everything from your own Morpho vault to your wallet.";
    case "morpho_vault_cap": return "Set a market's supply cap on your Morpho vault.";
    case "morpho_vault_accept_cap": return "Accept a pending supply cap on your Morpho vault.";
    case "morpho_vault_queue": return "Set the supply queue of your Morpho vault.";
    case "morpho_vault_reallocate": return "Move your Morpho vault's money between markets.";
    case "morpho_vault_fee_recipient": return "Make your wallet the fee recipient of your Morpho vault.";
    case "morpho_vault_fee": return "Set the performance fee of your Morpho vault (at most 50%).";
    case "morpho_vault_name": return "Rename your Morpho vault.";
    case "morpho_vault_symbol": return "Change the symbol of your Morpho vault.";
    case "weth_wrap":
      return `Wrap ${summary.amount} base units of ETH into WETH9.`;
    case "gmx_order": {
      // Decoded from the reviewed multicall: sendWnt(OrderVault, value) then
      // createOrder with the numbers tuple and flags the page already checked.
      const body = h.slice(8);
      const wordAt = (s: string, o: number): string => s.slice(o * 2, (o + 32) * 2);
      const uintAt = (s: string, o: number): bigint => wordUint(wordAt(s, o));
      const root = Number(uintAt(body, 0));
      const n = Number(uintAt(body, root));
      if (n !== 2) {
        return null;
      }
      const base = root + 32;
      const parts: string[] = [];
      for (let i = 0; i < 2; i++) {
        const off = Number(uintAt(body, root + 32 + i * 32));
        const start = base + off;
        const len = Number(uintAt(body, start));
        parts.push(body.slice((start + 32) * 2, (start + 32 + len) * 2));
      }
      const create = parts[1];
      if (!create) {
        return null;
      }
      const a = create.slice(8);
      const tuple = Number(uintAt(a, 0));
      const addrBase = tuple + Number(uintAt(a, tuple));
      const market = wordAddress(wordAt(a, addrBase + 4 * 32));
      // GMX stores a price as USD × 10^(30 − token decimals), so divide by
      // 10^(30 − decimals) to show USD. ETH has 18 decimals, BTC has 8.
      const indexDecimals =
        market === "0xb6fc4c9eb02c35a134044526c62bb15014ac0bcc" ? 18
        : market === "0x3a83246bddd60c4e71c91c10d9a66fd64399bbcf" ? 8
        : -1;
      if (indexDecimals < 0) {
        return null;
      }
      const kind = Number(uintAt(a, tuple + 9 * 32));
      const isLong = uintAt(a, tuple + 11 * 32) === 1n;
      const sizeUsd = formatTokenUnits(uintAt(a, tuple + 32), 30);
      const collateral = formatTokenUnits(uintAt(a, tuple + 64), 18);
      const acceptable = formatTokenUnits(uintAt(a, tuple + 128), 30 - indexDecimals);
      const fee = formatTokenUnits(uintAt(a, tuple + 160), 18);
      const side = isLong ? "long" : "short";
      const verb = kind === 2 ? "Open a" : "Reduce a";
      return `${verb} ${side} GMX position with ${collateral} ETH collateral, size ${sizeUsd} USD, acceptable price ${acceptable} USD, execution fee ${fee} ETH on Arbitrum Sepolia.`;
    }
    case "gmx_cancel": {
      return `Cancel the pending GMX order 0x${h.slice(8, 72)} on Arbitrum Sepolia.`;
    }
    case "cctp_approve": {
      const amount = parseDecimalUint256(summary.amount);
      if (amount === null) {
        return null;
      }
      return `Approve exactly ${formatTokenUnits(amount, 6)} USDC for Circle's TokenMessengerV2.`;
    }
    case "cctp_burn": {
      const domain = Number(wordUint(word(1)));
      const destination = domain === 6 ? "Base Sepolia" : domain === 2 ? "OP Sepolia" : domain === 3 ? "Arbitrum Sepolia" : "";
      if (!destination) {
        return null;
      }
      return `Send ${formatTokenUnits(wordUint(word(0)), 6)} USDC to ${destination} by Circle CCTP; Circle mints it to ${signer} and keeps up to ${formatTokenUnits(wordUint(word(5)), 6)} USDC.`;
    }
    case "eth": {
      const amount = parseDecimalUint256(summary.amount);
      return amount === null
        ? null
        : `Send ${formatTokenUnits(amount, 18)} ETH to ${normalizeAddress(summary.recipient)}.`;
    }
    case "erc20": {
      const amount = parseDecimalUint256(summary.amount);
      return amount === null
        ? null
        : `Send ${formatTokenUnits(amount, summary.decimals)} ${summary.asset.toUpperCase()} to ${normalizeAddress(summary.recipient)}.`;
    }
    case "approve": {
      const amount = parseDecimalUint256(summary.amount);
      return amount === null
        ? null
        : `Approve ${formatTokenUnits(amount, summary.decimals)} ${summary.asset.toUpperCase()} for ${normalizeAddress(summary.spender ?? "")}.`;
    }
    default:
      return null;
  }
}

// localTestNetworkURL returns the local test network's address for a switch to
// chain 31337, only in the exact form the Go bridge accepts, or "".
function localTestNetworkURL(session: SessionPayload): string {
  const url = session.localRpcUrl;
  if (session.targetChainId !== 31337 || typeof url !== "string") {
    return "";
  }
  const match = /^http:\/\/127\.0\.0\.1:([1-9][0-9]{3,4})$/.exec(url);
  const port = match ? Number(match[1]) : 0;
  return port >= 1024 && port <= 65535 ? url : "";
}

// An approval reaches the wallet only as the first half of a token sale, exactly
// [approve, sell] on the same token, router and amount, or of a Uniswap V3 trade
// (DA-84), checked by verifyTradeBatch.
function verifySalePair(calls: SessionCall[]): boolean {
  const kinds = calls.map((c) => c.summary?.kind);
  const trade = kinds.includes("trade") && !kinds.includes("sell");
  if (!kinds.includes("sell") && (!kinds.includes("approve") || trade)) {
    return true;
  }
  if (calls.length !== 2 || kinds[0] !== "approve" || kinds[1] !== "sell") {
    return false;
  }
  const a = calls[0]?.summary;
  const s = calls[1]?.summary;
  if (!a || !s) {
    return false;
  }
  return normalizeAddress(a.token) === normalizeAddress(s.token) &&
    normalizeAddress(a.recipient) === normalizeAddress(s.recipient) &&
    a.amount === s.amount && a.asset === s.asset;
}

function verifyStakeBatch(calls: SessionCall[], chain: number): boolean {
  const staking = calls.some((c) => c.summary?.kind.startsWith("stake_"));
  if (!staking) {
    return true;
  }
  return chain === 11155111 &&
    calls.length === 2 &&
    calls[0]?.summary.kind === "stake_approve" &&
    calls[1]?.summary.kind === "stake_wrap" &&
    calls[0].summary.amount === calls[1].summary.amount;
}

function verifyCCTPBatch(calls: SessionCall[], chain: number): boolean {
  const circle = calls.some((c) => c.summary?.kind.startsWith("cctp_"));
  if (!circle) {
    return true;
  }
  return chain === 11155111 &&
    calls.length === 2 &&
    calls[0]?.summary.kind === "cctp_approve" &&
    calls[1]?.summary.kind === "cctp_burn" &&
    calls[0].summary.amount === calls[1].summary.amount;
}

function verifyTradeBatch(calls: SessionCall[], chain: number): boolean {
  const lpBatch = calls.some((c) => c.summary?.kind.startsWith("lp_"));
  if (lpBatch) {
    if (chain !== 11155111) {
      return false;
    }
    const last = calls[calls.length - 1];
    if (!last || (last.summary.kind !== "lp_mint" && last.summary.kind !== "lp_increase")) {
      return false;
    }
    const lastData = (last.dataHex ?? "").toLowerCase().slice(2);
    const seen = new Set<string>();
    for (let i = 0; i < calls.length - 1; i++) {
      const c = calls[i];
      if (!c) {
        return false;
      }
      if (i === 0 && c.summary.kind === "weth_wrap") {
        continue;
      }
      const target = normalizeAddress(c.to);
      if (c.summary.kind !== "lp_approve" || !target || seen.has(target)) {
        return false;
      }
      seen.add(target);
      let wordIdx = last.summary.kind === "lp_increase" ? 1 : 5;
      if (target === SEPOLIA_WETH) {
        wordIdx++;
      }
      const start = 8 + wordIdx * 64;
      if (lastData.length < start + 64) {
        return false;
      }
      const desired = wordUint(lastData.slice(start, start + 64));
      if (desired <= 0n || desired.toString() !== c.summary.amount) {
        return false;
      }
    }
    return true;
  }
  const kinds = calls.map((c) => c.summary?.kind);
  const sale = kinds.includes("sell");
  const trade = calls.some((c) => c.summary?.kind === "trade" || (c.summary?.kind === "approve" && !sale));
  if (!trade) {
    return true;
  }
  if (calls.length !== 2 || kinds[0] !== "approve" || kinds[1] !== "trade") {
    return false;
  }
  const a = calls[0]?.summary;
  const t = calls[1]?.summary;
  if (!a || !t) {
    return false;
  }
  const aToken = normalizeAddress(a.token);
  const tToken = normalizeAddress(t.token);
  return !!aToken && aToken === tToken &&
    normalizeAddress(calls[0]?.to) === tToken &&
    a.amount === t.amount &&
    normalizeAddress(a.spender) === normalizeAddress(t.spender);
}

export function verifyBatchPairing(calls: SessionCall[], chain: number): boolean {
  // An upgrade batch holds upgrade calls only, so no payment rides along with it.
  const upgrades = calls.filter((c) => c.summary?.kind === "upgrade").length;
  if (upgrades > 0) {
    return upgrades === calls.length;
  }
  if (!verifyStakeBatch(calls, chain) || !verifyCCTPBatch(calls, chain)) {
    return false;
  }
  const morphoBatch = calls.some((c) => c.summary?.kind.startsWith("morpho_"));
  if (morphoBatch) {
    return chain === 11155111 && verifyMorphoBatch(calls);
  }
  return verifyTradeBatch(calls, chain) && verifySalePair(calls);
}

function isAtomicBatchSupported(capabilities: unknown, targetChainHex: string): boolean {
  if (!capabilities || typeof capabilities !== "object") {
    return false;
  }
  const wantKey = targetChainHex.toLowerCase();
  const entries = Object.entries(capabilities as Record<string, unknown>);
  for (const [chainKey, capVal] of entries) {
    if (chainKey.toLowerCase() !== wantKey) {
      continue;
    }
    if (!capVal || typeof capVal !== "object") {
      return false;
    }
    const atomic = (capVal as Record<string, unknown>).atomic as
      | Record<string, unknown>
      | undefined;
    if (!atomic || typeof atomic !== "object") {
      return false;
    }
    const status = atomic.status;
    return status === "supported" || status === "ready";
  }
  return false;
}

function extractBatchCallID(resp: unknown): string | null {
  if (typeof resp === "string" && resp.length > 0 && resp.length <= 128) {
    return resp;
  }
  if (resp && typeof resp === "object") {
    const id = (resp as Record<string, unknown>).id;
    if (typeof id === "string" && id.length > 0 && id.length <= 128) {
      return id;
    }
  }
  return null;
}

export function parseCallsStatus(
  raw: unknown
): { state: "pending" | "confirmed" | "failed"; txHash?: string; errorCode?: string } {
  if (!raw || typeof raw !== "object") {
    return { state: "failed", errorCode: "invalid_batch_status" };
  }
  const obj = raw as Record<string, unknown>;
  const receipts = Array.isArray(obj.receipts) ? obj.receipts : [];
  let firstHash: string | undefined;
  for (const r of receipts) {
    if (r && typeof r === "object") {
      const h = (r as Record<string, unknown>).transactionHash;
      if (isTxHashHex(h)) {
        firstHash = h;
        break;
      }
    }
  }

  const status = obj.status;
  if (typeof status === "number") {
    if (status === 100) {
      return { state: "pending" };
    }
    if (status === 200) {
      return firstHash
        ? { state: "confirmed", txHash: firstHash }
        : { state: "failed", errorCode: "missing_batch_tx_hash" };
    }
    if (status >= 400) {
      // A receipt's hash is the only proof the batch reached the chain.
      return { state: "failed", errorCode: `batch_status_${String(status)}`, txHash: firstHash };
    }
  }
  if (typeof status === "string") {
    const upper = status.toUpperCase();
    if (upper === "PENDING") {
      return { state: "pending" };
    }
    if (upper === "CONFIRMED") {
      return firstHash
        ? { state: "confirmed", txHash: firstHash }
        : { state: "failed", errorCode: "missing_batch_tx_hash" };
    }
    return { state: "failed", errorCode: "batch_failed" };
  }
  if (firstHash) {
    return { state: "confirmed", txHash: firstHash };
  }
  return { state: "pending" };
}

function sanitizeLabel(raw: unknown, fallback: string): string {
  if (typeof raw !== "string") {
    return fallback;
  }
  // Strip ASCII controls and Unicode bidi/invisible formatting characters to prevent UI spoofing.
  const cleaned = raw
    .replace(/[\x00-\x1f\x7f\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]/g, "")
    .trim();
  return cleaned.length > 0 ? cleaned.slice(0, 80) : fallback;
}

function chainIdHexOf(chainId: number): string {
  return "0x" + chainId.toString(16);
}

// RNS-25 guard: immediately before any signing, batch, or grant RPC, verify that
// eth_accounts matches expectedFrom and eth_chainId matches expectedChainId.
async function verifyConnectedSignerAndChain(
  provider: EIP1193Provider,
  expectedFrom: string,
  expectedChainId: number
): Promise<
  | { ok: true; address: string; chainIdHex: string }
  | { ok: false; errorCode: string; statusText: string; detailText: string; errorMessage?: string }
> {
  const wantFrom = normalizeAddress(expectedFrom);
  if (!wantFrom) {
    return {
      ok: false,
      errorCode: "invalid_expected_signer",
      statusText: "Invalid expected signer address.",
      detailText: "Retry this operation from Access Layer.",
    };
  }
  const accountsRaw = await safeRequest(provider, "eth_accounts");
  const accounts = Array.isArray(accountsRaw) ? accountsRaw : [];
  const activeAddress = typeof accounts[0] === "string" ? accounts[0] : "";
  const activeNorm = normalizeAddress(activeAddress);
  if (!activeNorm) {
    return {
      ok: false,
      errorCode: "no_accounts",
      statusText: "Wallet account is not connected.",
      detailText: "Unlock your wallet extension and reconnect from Access Layer before signing.",
    };
  }
  if (activeNorm !== wantFrom) {
    return {
      ok: false,
      errorCode: "signer_mismatch",
      statusText: "Wallet active account does not match the approved sender.",
      detailText: `Switch your wallet account to ${expectedFrom} and retry from Access Layer.`,
    };
  }

  // Before signing, the wallet is asked to switch to the approved chain (DA-14).
  const chain = await ensureWalletChain((m, p) => safeRequest(provider, m, p), expectedChainId, extractErrorCode, walletErrorText);
  if (!chain.ok) {
    return chain;
  }
  return { ok: true, address: expectedFrom, chainIdHex: chain.chainIdHex };
}

// walletErrorText returns a short printable copy of the wallet's own error
// message, so Access Layer can record why a signature failed.
function walletErrorText(err: unknown): string {
  const raw =
    err && typeof err === "object" && typeof (err as { message?: unknown }).message === "string"
      ? ((err as { message: string }).message)
      : typeof err === "string"
        ? err
        : "";
  return raw.replace(/[\u0000-\u001f\u007f]/g, " ").trim().slice(0, 300);
}

// Shows permission failures locally without forwarding wallet error text to the app or model.
function grantFailureDetail(err: unknown, code: number | null): string {
  let guidance = "Retry from Access Layer after checking your wallet extension.";
  if (code === 4200 || code === -32601) {
    guidance = "This wallet does not support the requested execution permission. Check its Advanced Permissions support for this network.";
  } else if (code === -32602) {
    guidance = "The wallet rejected the permission request parameters. Report this code and the wallet message below.";
  } else if (code === -32002) {
    guidance = "A wallet request is already pending. Open the extension and finish or reject it before retrying.";
  } else if (code === -32603) {
    guidance = "The wallet reported an internal error while processing the permission. Report your wallet version and the message below.";
  }
  const message = walletErrorText(err);
  return `${guidance}${code === null ? "" : ` Error code: ${code}.`}${message ? ` Wallet message: ${message}` : " The wallet supplied no error message."}`;
}

async function runBridge(): Promise<void> {
  const statusEl = document.getElementById("status-text");
  const detailEl = document.getElementById("detail-text");
  const codeCardEl = document.getElementById("code-card");
  const matchingCodeEl = document.getElementById("matching-code");
  const opMetaEl = document.getElementById("op-meta");
  const pickerEl = document.getElementById("provider-picker");
  const providerListEl = document.getElementById("provider-list");
  const guidanceEl = document.getElementById("guidance-box");
  const callCardEl = document.getElementById("call-card");
  const callSummaryEl = document.getElementById("call-summary");
  const callDetailEl = document.getElementById("call-detail");
  const callTokensEl = document.getElementById("call-tokens");
  const callTargetEl = document.getElementById("call-target");

  const setStatus = (text: string, cls?: "ok" | "error"): void => {
    if (!statusEl) return;
    statusEl.textContent = text;
    statusEl.className = cls ? `status-line ${cls}` : "status-line";
  };

  const setDetail = (text: string): void => {
    if (detailEl) detailEl.textContent = text;
  };

  const setGuidance = (text: string): void => {
    if (!guidanceEl) return;
    guidanceEl.textContent = text;
    guidanceEl.hidden = text.length === 0;
  };

  // Immediately capture the one-time bootstrap token from location.hash and clear the fragment (DA-14).
  const rawHash = window.location.hash.startsWith("#")
    ? window.location.hash.slice(1)
    : "";
  if (window.location.hash !== "" || window.location.href.includes("#")) {
    window.history.replaceState(
      null,
      "",
      window.location.pathname + window.location.search
    );
  }

  if (!rawHash || !/^[0-9a-f]{64}$/i.test(rawHash)) {
    setStatus("Missing or invalid bridge session token.", "error");
    setDetail(
      "Start a wallet action from the Access Layer desktop app."
    );
    return;
  }

  // Atomically exchange the one-time bootstrap token for an in-memory session token.
  let session: SessionPayload;
  try {
    const resp = await fetch("/session", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ token: rawHash }),
      credentials: "omit",
      cache: "no-store",
      redirect: "error",
    });
    if (!resp.ok) {
      setStatus("This wallet bridge link is expired or already used.", "error");
      setDetail(
        `Session exchange rejected (HTTP ${resp.status}). Start a fresh request from Access Layer.`
      );
      return;
    }
    session = (await resp.json()) as SessionPayload;
  } catch {
    setStatus("Unable to reach the Access Layer desktop bridge.", "error");
    setDetail("Ensure the Access Layer desktop app is running and retry.");
    return;
  }

  if (codeCardEl && matchingCodeEl && opMetaEl) {
    codeCardEl.hidden = false;
    matchingCodeEl.textContent = session.matchingCode;
    if (session.kind === "switch" && session.targetChainName && session.targetChainId) {
      opMetaEl.textContent = `Requested action: Switch network to ${session.targetChainName} (chain ID ${session.targetChainId})`;
    } else if (session.signTx?.summary.kind.startsWith("stake_")) {
      const s = session.signTx.summary;
      opMetaEl.textContent = `Lido Sepolia: ${s.kind.slice(6)} ${s.amount} ${s.asset} base units for ${s.recipient ?? ""}.`;
    } else if (session.signTx?.summary.kind.startsWith("lend_")) {
      const s = session.signTx.summary;
      opMetaEl.textContent = `Aave Sepolia: ${s.kind.slice(5)} ${s.amount} ${s.asset} base units for ${s.recipient ?? ""}.`;
    } else if (session.kind === "sign_tx" && session.signTx && session.signTx.summary.kind === "trade") {
      const t = session.signTx.summary;
      opMetaEl.textContent = `Requested action: Trade ${t.amount} base units of ${t.asset} for at least ${t.minOut ?? "?"} base units of ${t.assetOut ?? "?"} on ${session.targetChainName ?? "configured chain"}`;
    } else if (session.kind === "sign_tx" && session.signTx) {
      const s = session.signTx.summary;
      if (s.kind === "swap") {
        opMetaEl.textContent = `Requested action: Sign a swap of ETH for token ${s.token ?? ""} through router ${s.recipient} on ${session.targetChainName ?? "configured chain"}`;
      } else if (s.kind === "eth" || s.kind === "erc20") {
        opMetaEl.textContent = describeTransferSummary(session.signTx.from, {
          to: session.signTx.to,
          valueHex: session.signTx.valueHex,
          dataHex: session.signTx.dataHex,
          summary: s,
        }, session.targetChainName, session.targetChainId) ?? "Transaction payload did not match reviewed summary.";
      } else {
        const described = describeSignTx(session.signTx.from, {
          to: session.signTx.to,
          valueHex: session.signTx.valueHex,
          dataHex: session.signTx.dataHex,
          summary: s,
        }, session.targetChainId);
        opMetaEl.textContent = described ?? "Transaction payload did not match reviewed summary.";
      }
    } else if (session.kind === "send_batch" && session.sendBatch && session.sendBatch.calls[1]?.summary.kind === "trade") {
      const t = session.sendBatch.calls[1].summary;
      opMetaEl.textContent = `Requested action: Approve and trade ${t.amount} base units of ${t.asset} for at least ${t.minOut ?? "?"} base units of ${t.assetOut ?? "?"} in one atomic batch on ${session.targetChainName ?? "configured chain"}`;
    } else if (session.kind === "sign_call" && session.signCall) {
      opMetaEl.textContent = `Requested action: Sign one contract call on ${session.targetChainName ?? "configured chain"}`;
    } else if (session.kind === "send_batch" && session.sendBatch && session.sendBatch.calls.every((c) => c.summary.kind === "upgrade")) {
      opMetaEl.textContent = `Requested action: Switch your account to a smart account (EIP-7702) on ${session.targetChainName ?? "configured chain"}. The calls send nothing.`;
    } else if (session.kind === "send_batch" && session.sendBatch) {
      opMetaEl.textContent = `Requested action: Sign atomic batch (${String(session.sendBatch.calls.length)} payments) on ${session.targetChainName ?? "configured chain"}`;
    } else if (session.kind === "send_calls" && session.sendCalls && Array.isArray(session.sendCalls.calls)) {
      opMetaEl.textContent = `Requested action: Sign ${String(session.sendCalls.calls.length)} contract calls together on ${session.targetChainName ?? "configured chain"}`;
    } else if (session.kind === "request_grant" && session.requestGrant) {
      opMetaEl.textContent = `Requested action: Approve ERC-7715 ${session.requestGrant.asset} spending permission on ${session.targetChainName ?? "configured chain"}`;
    } else if (session.kind === "disable_grant" && session.disableGrant) {
      opMetaEl.textContent = `Requested action: Revoke a spending permission on ${session.targetChainName ?? "configured chain"}`;
    } else if (session.kind === "railgun" && session.railgun) {
      const action = session.railgun.action;
      opMetaEl.textContent = action === "sync"
        ? "Requested action: Sync your Railgun private balance (no signature)"
        : action === "shield"
          ? "Requested action: Shield tokens into Railgun (wallet signature)"
          : action === "send"
            ? "Requested action: Send the Railgun transaction Access Layer reviewed (wallet signature)"
            : "Requested action: Private Railgun transfer (wallet signature)";
    } else {
      opMetaEl.textContent = "Requested action: Connect wallet (read address and chain ID only)";
    }
  }

  // Independently decode a typed contract call and check it against Go's session.
  // The decoded text is shown before any wallet is chosen or asked.
  const preparedCall =
    session.kind === "sign_call" && session.signCall ? prepareSignCall(session.signCall, Date.now(), session.targetChainId ?? 0) : null;
  const preparedCalls =
    session.kind === "send_calls" && session.sendCalls ? prepareSendCalls(session.sendCalls, Date.now(), session.targetChainId ?? 0) : null;
  const preparedDisable =
    session.kind === "disable_grant" && session.disableGrant ? prepareDisableGrant(session.disableGrant) : null;
  const showCall = (summary: string, detail: string, tokens: string, targetLine: string): void => {
    if (!callCardEl || !callSummaryEl || !callDetailEl || !callTokensEl || !callTargetEl) {
      return;
    }
    callSummaryEl.textContent = summary;
    callDetailEl.textContent = detail;
    callDetailEl.hidden = detail.length === 0;
    callTokensEl.textContent = tokens;
    callTokensEl.hidden = tokens.length === 0;
    callTargetEl.textContent = targetLine;
    callCardEl.hidden = false;
  };
  if (preparedCall?.ok) {
    showCall(preparedCall.summary, preparedCall.detail, preparedCall.tokens, `Contract: ${preparedCall.target}`);
    if (preparedCall.step && opMetaEl) {
      opMetaEl.textContent = `Requested action: Sign step ${String(preparedCall.step.index)} of ${String(preparedCall.step.count)} of the calls sent one at a time on ${session.targetChainName ?? "configured chain"}`;
    }
  }
  if (preparedCalls?.ok) {
    showCall(preparedCalls.summary, preparedCalls.detail, preparedCalls.tokens, preparedCalls.target);
  }
  if (preparedDisable?.ok) {
    showCall(preparedDisable.summary, preparedDisable.detail, "", `Contract: ${preparedDisable.target}`);
  }

  let submitted = false;
  const submitResult = async (body: ResultBody): Promise<boolean> => {
    if (submitted) {
      return false;
    }
    submitted = true;
    try {
      const resp = await fetch("/result", {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-Bridge-Session": session.sessionToken,
        },
        body: JSON.stringify(body),
        credentials: "omit",
        cache: "no-store",
        redirect: "error",
      });
      if ((resp.status === 400 || resp.status === 413) && body.status === "ok") {
        // Go rejected the wallet's response without consuming the session.
        // Report that once so Access Layer ends the operation instead of waiting for expiry.
        submitted = false;
        const reported = await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName: body.providerName,
          errorCode: "invalid_wallet_response",
        });
        setStatus("The wallet returned an address or chain ID Access Layer could not accept.", "error");
        setDetail(
          reported
            ? "Nothing was saved. Check the wallet extension, then retry from Access Layer."
            : "Nothing was saved. Retry from Access Layer."
        );
        return false;
      }
      if (resp.status === 500) {
        setStatus("Access Layer could not save the wallet result.", "error");
        setDetail("Nothing was saved. Retry from Access Layer.");
        return false;
      }
      if (!resp.ok) {
        setStatus("Operation is no longer active in Access Layer.", "error");
        setDetail(
          `Result was not accepted (HTTP ${resp.status}). The operation may have been canceled, expired, or superseded.`
        );
        return false;
      }
      return true;
    } catch {
      setStatus("Failed to deliver result to Access Layer.", "error");
      return false;
    }
  };

  // A session whose payload does not decode to the reviewed summary is
  // refused here, before any provider call, and the refusal is reported.
  const genericSignKinds = new Set([
    "flash_deploy", "flash_arb", "bridge_deposit", "cctp_approve", "cctp_burn",
    "gmx_order", "gmx_cancel", "eth", "erc20", "approve",
    "weth_wrap",
    "lp_approve", "lp_mint", "lp_increase", "lp_decrease", "lp_collect", "lp_burn",
    "morpho_approve", "morpho_vault_deposit", "morpho_vault_withdraw", "morpho_vault_redeem",
    "morpho_supply", "morpho_withdraw", "morpho_collateral_supply", "morpho_collateral_withdraw",
    "morpho_borrow", "morpho_repay", "morpho_market_create", "morpho_vault_create",
    "morpho_myvault_withdraw", "morpho_myvault_redeem", "morpho_vault_cap", "morpho_vault_accept_cap",
    "morpho_vault_queue", "morpho_vault_reallocate", "morpho_vault_fee_recipient", "morpho_vault_fee",
    "morpho_vault_name", "morpho_vault_symbol",
  ]);
  if (session.kind === "sign_tx" && session.signTx && session.signTx.summary &&
      (session.signTx.summary.kind === "morpho_approve" || session.signTx.summary.kind === "morpho_approve_vault" ||
        (genericSignKinds.has(session.signTx.summary.kind) &&
          describeSignTx(session.signTx.from, {
            to: session.signTx.to,
            valueHex: session.signTx.valueHex,
            dataHex: session.signTx.dataHex,
            summary: session.signTx.summary,
          }, session.targetChainId) === null))) {
    setStatus("Transaction payload did not match reviewed summary.", "error");
    setDetail("No wallet signature was requested.");
    await submitResult({
      operationId: session.operationId,
      status: "error",
      errorCode: payloadMismatchErrorCode(),
    });
    return;
  }

  // A Railgun send (DA-54) asks the wallet to sign the exact calls Go reviewed. It loads
  // no engine; the background engine built the calls and syncs afterwards.
  const runRailgunSend = async (
    request: (method: string, params?: unknown[]) => Promise<unknown>,
    wallet: { address: string; chainIdHex: string; providerName: string },
  ): Promise<void> => {
    const rg = session.railgun as SessionRailgun & {
      calls?: { to: string; data: string; valueHex: string }[];
      proxyToken?: string;
      deadlineMs?: number;
    };
    const calls = rg.calls ?? [];
    const deadline = (rg.deadlineMs ?? Date.now() + 300000) - 30000;
    const fail = async (status: "error" | "rejected", code: string, text: string): Promise<void> => {
      setStatus(text, "error");
      await submitResult({ operationId: session.operationId, status, errorCode: code, providerName: wallet.providerName });
    };
    if (calls.length < 1 || calls.length > 2 || !/^[0-9a-f]{64}$/.test(rg.proxyToken ?? "")) {
      await fail("error", "railgun_bad_session", "The Railgun transaction could not be prepared.");
      return;
    }
    let txHash: string | undefined;
    let batchCallId: string | undefined;
    try {
      setStatus("Approve the Railgun transaction in your wallet.");
      if (calls.length === 1) {
        const c = calls[0]!;
        const hash = await request("eth_sendTransaction", [{ from: rg.from, to: c.to, data: c.data, value: c.valueHex, chainId: "0x" + rg.chainId.toString(16) }]);
        if (!isTxHashHex(hash)) throw new Error("wallet returned no transaction hash");
        txHash = hash;
      } else {
        const resp = await request("wallet_sendCalls", [{
          version: "2.0.0", from: rg.from, chainId: "0x" + rg.chainId.toString(16), atomicRequired: true,
          calls: calls.map((c) => ({ to: c.to, data: c.data, value: c.valueHex })),
        }]);
        const id = typeof resp === "string" ? resp : (resp as { id?: unknown })?.id;
        if (typeof id !== "string" || id.length === 0 || id.length > 256) throw new Error("wallet returned no batch id");
        batchCallId = id;
        setStatus("Waiting for the transaction to be mined...");
        while (Date.now() < deadline) {
          const st = parseCallsStatus(await request("wallet_getCallsStatus", [id]).catch(() => null));
          if (st.state === "confirmed") { txHash = st.txHash; break; }
          if (st.state === "failed") {
            // Only a receipt with a hash shows the batch reached the chain; a wallet can answer
            // 500 for a batch it failed before asking, with no receipt.
            const onChain = !!st.txHash;
            if (st.txHash) setDetail(st.txHash);
            await fail("error", onChain ? "railgun_tx_reverted" : "railgun_batch_not_sent",
              onChain ? "The Railgun transaction failed on chain." : "Your wallet did not put the transaction on chain.");
            return;
          }
          await new Promise((resolve) => window.setTimeout(resolve, 3000));
        }
      }
    } catch (err) {
      const code = (err as { code?: unknown })?.code;
      if (code === 4001 || code === "ACTION_REJECTED") {
        await fail("rejected", "user_rejected", "You declined the transaction in your wallet.");
      } else {
        await fail("error", "wallet_send_failed", "The wallet could not send the transaction.");
      }
      return;
    }
    // Wait for the receipt through the Go RPC proxy, so a revert is reported as one.
    if (txHash) {
      setStatus("Waiting for the transaction to be mined...");
      setDetail(txHash);
      while (Date.now() < deadline) {
        const resp = await fetch(`/railgun/p/${rg.proxyToken}/rpc`, {
          method: "POST", headers: { "Content-Type": "application/json" }, cache: "no-store",
          body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "eth_getTransactionReceipt", params: [txHash] }),
        }).catch(() => null);
        const body = resp && resp.ok ? ((await resp.json().catch(() => null)) as { result?: { status?: string } } | null) : null;
        const status = body?.result?.status;
        if (status === "0x1") break;
        if (typeof status === "string") { await fail("error", "railgun_tx_reverted", "The Railgun transaction failed on chain."); return; }
        await new Promise((resolve) => window.setTimeout(resolve, 4000));
      }
    }
    const accepted = await submitResult({
      operationId: session.operationId, status: "ok", address: wallet.address, chainIdHex: wallet.chainIdHex,
      providerName: wallet.providerName, txHash, batchCallId,
    });
    if (accepted) {
      setStatus("Sent. Access Layer updates your private balance in the background.", "ok");
      setDetail("You can close this tab.");
    }
  };

  // A Railgun operation runs the engine from /railgun.js (DA-52).
  const runRailgun = async (
    request: (method: string, params?: unknown[]) => Promise<unknown>,
    wallet: { address: string; chainIdHex: string; providerName: string } | null
  ): Promise<void> => {
    const rg = session.railgun;
    if (!rg) {
      await submitResult({ operationId: session.operationId, status: "error", errorCode: "railgun_bad_session" });
      return;
    }
    let mod: RailgunModule;
    try {
      mod = await loadRailgun();
    } catch {
      setStatus("The Railgun engine could not load.", "error");
      await submitResult({ operationId: session.operationId, status: "error", errorCode: "railgun_load_failed" });
      return;
    }
    const outcome = await mod.run(rg, {
      request,
      status: (text, detail) => { setStatus(text); setDetail(detail ?? ""); },
      callsStatus: async (id) => parseCallsStatus(await request("wallet_getCallsStatus", [id])),
    });
    session.railgun = undefined;
    if (outcome.status !== "ok") {
      setStatus(outcome.status === "rejected" ? "The Railgun operation was declined." : "The Railgun operation failed.", "error");
      await submitResult({ operationId: session.operationId, status: outcome.status, errorCode: outcome.errorCode, providerName: wallet?.providerName });
      return;
    }
    const accepted = await submitResult({
      operationId: session.operationId,
      status: "ok",
      ...(wallet ? { address: wallet.address, chainIdHex: wallet.chainIdHex, providerName: wallet.providerName } : {}),
      zkAddress: outcome.zkAddress,
      spendingPublicKey: outcome.spendingPublicKeyHex,
      balances: outcome.balances,
      scanComplete: outcome.scanComplete,
      scanPercent: outcome.scanPercent,
      txHash: outcome.txHash,
      batchCallId: outcome.batchCallId,
    });
    if (accepted) {
      setStatus(
        rg.action === "sync"
          ? outcome.scanComplete ? "Private balance synced." : `Sync paused at ${outcome.scanPercent ?? 0}%. Start it again in Access Layer to continue.`
          : outcome.scanComplete ? "Mined. Private balance updated." : outcome.balances === undefined && outcome.scanPercent === undefined ? "Sent to your wallet. It was not mined yet when this page stopped waiting." : "Mined. The balance update did not finish; sync again in Access Layer.",
        "ok",
      );
      setDetail(outcome.scanComplete || !outcome.detail ? "You can close this tab." : `${outcome.detail} You can close this tab.`);
    }
  };

  if (session.kind === "railgun" && session.railgun?.action === "sync") {
    // A sync reads only: no wallet is needed.
    await runRailgun(() => Promise.reject(new Error("no wallet for sync")), null);
    return;
  }

  // Discover injected wallets exclusively via EIP-6963 (never trusting icons or HTML).
  setStatus("Discovering browser wallets (EIP-6963)...");
  const discovered: EIP6963ProviderDetail[] = [];
  const seenKeys = new Set<string>();

  const onAnnounce = (event: Event): void => {
    const custom = event as CustomEvent<EIP6963ProviderDetail>;
    const detail = custom.detail;
    if (!detail || !detail.provider || typeof detail.provider.request !== "function") {
      return;
    }
    const info = detail.info ?? {};
    const dedupKey =
      typeof info.uuid === "string" && info.uuid.length > 0
        ? info.uuid
        : `${String(info.rdns ?? "")}|${String(info.name ?? "")}`;
    if (seenKeys.has(dedupKey)) {
      return;
    }
    seenKeys.add(dedupKey);
    discovered.push(detail);
  };

  window.addEventListener("eip6963:announceProvider", onAnnounce);
  window.dispatchEvent(new Event("eip6963:requestProvider"));
  await new Promise((resolve) => window.setTimeout(resolve, 250));
  window.removeEventListener("eip6963:announceProvider", onAnnounce);

  if (discovered.length === 0) {
    setStatus("No EIP-6963 browser wallet detected.", "error");
    setDetail(
      "Open the browser profile that has your Ethereum wallet extension (such as MetaMask) installed and unlocked, then retry from Access Layer."
    );
    await submitResult({
      operationId: session.operationId,
      status: "no_provider",
      errorCode: "no_provider",
    });
    return;
  }

  const executeWithProvider = async (entry: EIP6963ProviderDetail): Promise<void> => {
    if (pickerEl) {
      pickerEl.hidden = true;
    }
    const providerName = sanitizeLabel(entry.info?.name, "Browser Wallet");
    const provider = entry.provider;

    // Sends one reviewed contract call after the RNS-25 guard and reports the outcome.
    // gas is the simulated limit from Go, so the wallet need not estimate it again
    // before an earlier step lands. chainId lets the wallet refuse the send if its
    // network changed after the guard.
    const sendReviewedCall = async (
      from: string,
      targetChainId: number,
      tx: { to: string; value: string; data: string; gas: string },
      waitingDetail: string
    ): Promise<void> => {
      try {
        const guard = await verifyConnectedSignerAndChain(provider, from, targetChainId);
        if (!guard.ok) {
          setStatus(guard.statusText, "error");
          setDetail(guard.detailText);
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: guard.errorCode,
            errorMessage: guard.errorMessage,
          });
          return;
        }

        setStatus(`Waiting for ${providerName} transaction signature...`);
        setDetail(waitingDetail);
        const txHashRaw = await safeRequest(provider, "eth_sendTransaction", [
          {
            from: guard.address,
            to: tx.to,
            value: tx.value,
            data: tx.data,
            gas: tx.gas,
            chainId: chainIdHexOf(targetChainId),
          },
        ]);
        if (!isTxHashHex(txHashRaw)) {
          setStatus("Wallet returned an invalid transaction hash.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "invalid_tx_hash",
          });
          return;
        }
        const accepted = await submitResult({
          operationId: session.operationId,
          status: "ok",
          address: guard.address,
          chainIdHex: guard.chainIdHex,
          txHash: txHashRaw,
          providerName,
        });
        if (accepted) {
          setStatus("Transaction submitted.", "ok");
          setDetail(`Reported transaction ${txHashRaw}. You may return to Access Layer and close this tab.`);
        }
      } catch (err) {
        const code = extractErrorCode(err);
        if (code === 4001) {
          setStatus("Transaction rejected in wallet.", "error");
          setDetail("No transaction was sent.");
          await submitResult({
            operationId: session.operationId,
            status: "rejected",
            providerName,
            errorCode: "4001",
          });
          return;
        }
        setStatus("Transaction signing failed.", "error");
        setDetail("Check your wallet extension and retry from Access Layer.");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: code !== null ? String(code) : "sign_error",
        });
      }
    };

    // Sends 2 to 10 reviewed calls through EIP-5792 wallet_sendCalls with atomic execution
    // required, after the RNS-25 guard and a capability check, and reports the outcome. A
    // wallet without atomic batches on this chain gets no wallet_sendCalls, and the page
    // answers atomic_unsupported.
    const sendAtomicCalls = async (
      from: string,
      targetChainId: number,
      targetChainHex: string,
      calls: { to: string; valueHex: string; dataHex: string }[],
      texts: { unsupportedStatus: string; unsupportedDetail: string; waitingDetail: string; rejectedDetail: string }
    ): Promise<void> => {
      let sent = false;
      try {
        // RNS-25 guard: verify connected eth_accounts and eth_chainId before wallet_getCapabilities / wallet_sendCalls.
        const guard = await verifyConnectedSignerAndChain(
          provider,
          from,
          targetChainId
        );
        if (!guard.ok) {
          setStatus(guard.statusText, "error");
          setDetail(guard.detailText);
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: guard.errorCode,
            errorMessage: guard.errorMessage,
          });
          return;
        }

        // Check EIP-5792 atomic batch capability before invoking wallet_sendCalls.
        let atomicOK = false;
        try {
          const caps = await safeRequest(provider, "wallet_getCapabilities", [
            guard.address,
            [targetChainHex],
          ]);
          atomicOK = isAtomicBatchSupported(caps, targetChainHex);
        } catch {
          atomicOK = false;
        }
        if (!atomicOK) {
          setStatus(texts.unsupportedStatus, "error");
          setDetail(texts.unsupportedDetail);
          await submitResult({
            operationId: session.operationId,
            status: "atomic_unsupported",
            providerName,
            errorCode: "atomic_unsupported",
          });
          return;
        }

        setStatus(`Waiting for ${providerName} atomic batch confirmation...`);
        setDetail(texts.waitingDetail);
        const formattedCalls = calls.map((c) => {
          const out: Record<string, string> = { to: c.to, value: c.valueHex };
          if (c.dataHex && c.dataHex !== "0x") {
            out.data = c.dataHex;
          }
          return out;
        });

        const sendResp = await safeRequest(provider, "wallet_sendCalls", [
          {
            version: "2.0.0",
            chainId: targetChainHex,
            from: guard.address,
            atomicRequired: true,
            calls: formattedCalls,
          },
        ]);
        const batchCallId = extractBatchCallID(sendResp);
        if (!batchCallId) {
          setStatus("Wallet did not return a valid batch call ID.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "invalid_batch_call_id",
          });
          return;
        }

        sent = true;
        setStatus("Waiting for batch transaction hash...");
        let resolvedHash: string | undefined;
        let failedCode: string | undefined;
        for (let attempt = 0; attempt < MAX_BATCH_POLLS; attempt++) {
          const statusRaw = await safeRequest(provider, "wallet_getCallsStatus", [
            batchCallId,
          ]);
          const parsed = parseCallsStatus(statusRaw);
          if (parsed.state === "confirmed" && parsed.txHash) {
            resolvedHash = parsed.txHash;
            break;
          }
          if (parsed.state === "failed") {
            failedCode = parsed.errorCode ?? "batch_failed";
            break;
          }
          await new Promise((resolve) => window.setTimeout(resolve, BATCH_POLL_INTERVAL_MS));
        }

        if (!resolvedHash) {
          if (failedCode === undefined) {
            setStatus(BATCH_STATUS_UNKNOWN_TEXT, "error");
            setDetail(BATCH_STATUS_UNKNOWN_DETAIL);
          } else {
            setStatus("Batch transaction did not complete.", "error");
          }
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: failedCode ?? "batch_timeout",
          });
          return;
        }

        const accepted = await submitResult({
          operationId: session.operationId,
          status: "ok",
          address: guard.address,
          chainIdHex: guard.chainIdHex,
          batchCallId,
          txHash: resolvedHash,
          providerName,
        });
        if (accepted) {
          setStatus("Atomic batch submitted.", "ok");
          setDetail(
            `Reported batch transaction ${resolvedHash}. You may return to Access Layer and close this tab.`
          );
        }
      } catch (err) {
        if (sent) {
          // A status poll failed, a 4001 included: the batch itself may still be sent.
          setStatus(BATCH_STATUS_UNKNOWN_TEXT, "error");
          setDetail(BATCH_STATUS_UNKNOWN_DETAIL);
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "batch_status_unknown",
          });
          return;
        }
        const code = extractErrorCode(err);
        if (code === 4001) {
          setStatus("Atomic batch rejected in wallet.", "error");
          setDetail(texts.rejectedDetail);
          await submitResult({
            operationId: session.operationId,
            status: "rejected",
            providerName,
            errorCode: "4001",
          });
          return;
        }
        setStatus("Atomic batch failed.", "error");
        setDetail("Check your wallet extension and retry from Access Layer.");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: code !== null ? String(code) : "batch_error",
        });
      }
    };

    // Refuses a typed contract call that failed the page's own decode, before any wallet RPC.
    const refuseCall = async (statusText: string, errorCode: string): Promise<void> => {
      setStatus(statusText, "error");
      setDetail("No wallet signature was requested.");
      await submitResult({
        operationId: session.operationId,
        status: "error",
        providerName,
        errorCode,
      });
    };

    if (session.kind === "connect") {
      setStatus(`Waiting for ${providerName} connection approval...`);
      setDetail("Approve the account access request in your wallet extension.");
      try {
        const accountsRaw = await safeRequest(provider, "eth_requestAccounts");
        const accounts = Array.isArray(accountsRaw) ? accountsRaw : [];
        const address = typeof accounts[0] === "string" ? accounts[0] : "";
        if (!address) {
          setStatus("Wallet returned no accounts.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "no_accounts",
          });
          return;
        }
        const chainRaw = await safeRequest(provider, "eth_chainId");
        const chainIdHex = typeof chainRaw === "string" ? chainRaw : "";
        const accepted = await submitResult({
          operationId: session.operationId,
          status: "ok",
          address,
          chainIdHex,
          providerName,
        });
        if (accepted) {
          setStatus("Wallet connected.", "ok");
          setDetail(
            `Reported address ${address} on chain ${chainIdHex}. You may return to Access Layer and close this tab.`
          );
        }
      } catch (err) {
        const code = extractErrorCode(err);
        if (code === 4001) {
          setStatus("Connection rejected in wallet.", "error");
          setDetail("No account was shared with Access Layer.");
          await submitResult({
            operationId: session.operationId,
            status: "rejected",
            providerName,
            errorCode: "4001",
          });
          return;
        }
        setStatus("Wallet connection failed.", "error");
        setDetail("Check that your wallet extension is unlocked and try again.");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: code !== null ? String(code) : "provider_error",
        });
      }
      return;
    }

    if (session.kind === "switch") {
      // Switch network flow (DA-14): wallet_switchEthereumChain -> eth_chainId + eth_accounts recheck.
      const targetHex = session.targetChainHex ?? "";
      const targetName = session.targetChainName ?? "target network";
      setStatus(`Requesting ${providerName} to switch to ${targetName}...`);
      setDetail("Approve the network switch prompt in your wallet extension.");
      try {
        await safeRequest(provider, "wallet_switchEthereumChain", [
          { chainId: targetHex },
        ]);
        const chainRaw = await safeRequest(provider, "eth_chainId");
        const chainIdHex = typeof chainRaw === "string" ? chainRaw : "";
        const parsedChainId = parseChainHex(chainIdHex);
        if (
          session.targetChainId !== undefined &&
          parsedChainId !== session.targetChainId
        ) {
          setStatus(`Wallet did not switch to ${targetName}.`, "error");
          setDetail(
            `Wallet reported chain ${chainIdHex || "unknown"} instead of ${targetHex}. Retry from Access Layer.`
          );
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "chain_mismatch",
          });
          return;
        }
        // Re-read eth_accounts (NOT eth_requestAccounts) to avoid redundant permission prompts (DA-14).
        const accountsRaw = await safeRequest(provider, "eth_accounts");
        const accounts = Array.isArray(accountsRaw) ? accountsRaw : [];
        const address = typeof accounts[0] === "string" ? accounts[0] : "";
        if (!address) {
          setStatus("Wallet account unavailable after network switch.", "error");
          setDetail("Reconnect your wallet from Access Layer to share an account.");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "no_accounts",
          });
          return;
        }
        const accepted = await submitResult({
          operationId: session.operationId,
          status: "ok",
          address,
          chainIdHex,
          providerName,
        });
        if (accepted) {
          setStatus(`Switched to ${targetName}.`, "ok");
          setDetail(
            `Confirmed account ${address} on chain ${chainIdHex}. You may return to Access Layer and close this tab.`
          );
        }
      } catch (err) {
        const code = extractErrorCode(err);
        if (code === 4902) {
          setStatus(`${targetName} is not configured in ${providerName}.`, "error");
          const localRpc = localTestNetworkURL(session);
          if (localRpc) {
            // The address of the local test network on this Mac holds no secret.
            setDetail("Access Layer does not call wallet_addEthereumChain. Add the local test network in your wallet with these details.");
            setGuidance(
              `Add the local test network manually in your wallet extension:\n` +
                `- Network Name: Local test network\n` +
                `- Chain ID: ${String(session.targetChainId ?? "")} (${targetHex})\n` +
                `- RPC URL: ${localRpc}\n` +
                `- Currency Symbol: ETH\n\n` +
                `After adding the network in your wallet, return to Access Layer and click Switch Network again.`
            );
          } else {
            setDetail("Access Layer does not call wallet_addEthereumChain or expose your RPC URL.");
            setGuidance(
              `Add ${targetName} manually in your wallet extension:\n` +
                `- Network Name: ${targetName}\n` +
                `- Chain ID: ${String(session.targetChainId ?? "")} (${targetHex})\n` +
                `- RPC URL: enter your own RPC URL (for local Anvil, ensure wallet and Access Layer point to the same loopback node)\n\n` +
                `After adding the network in your wallet, return to Access Layer and click Switch Network again.`
            );
          }
          await submitResult({
            operationId: session.operationId,
            status: "unrecognized_chain",
            providerName,
            errorCode: "4902",
          });
          return;
        }
        if (code === 4001) {
          setStatus("Network switch rejected in wallet.", "error");
          setDetail("Your wallet network was left unchanged.");
          await submitResult({
            operationId: session.operationId,
            status: "rejected",
            providerName,
            errorCode: "4001",
          });
          return;
        }
        setStatus("Network switch failed.", "error");
        setDetail("Ensure your wallet extension is unlocked and retry from Access Layer.");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: code !== null ? String(code) : "switch_error",
        });
      }
      return;
    }

    if (session.kind === "sign_tx") {
      const signReq = session.signTx;
      const targetChainId = session.targetChainId;
      if (!signReq || !targetChainId) {
        setStatus("Invalid signing session payload.", "error");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: "invalid_session_payload",
        });
        return;
      }
      // Independently decode calldata and verify exact parity against Go's summary.
      // A Morpho approval only travels in a batch with the action that spends it (DA-44).
      if (
        signReq.summary.kind === "morpho_approve" || signReq.summary.kind === "morpho_approve_vault" ||
        !verifyCallAgainstSummary(signReq.from, {
          to: signReq.to,
          valueHex: signReq.valueHex,
          dataHex: signReq.dataHex,
          summary: signReq.summary,
        }, targetChainId)
      ) {
        setStatus("Transaction payload did not match reviewed summary.", "error");
        setDetail("No wallet signature was requested.");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: payloadMismatchErrorCode(),
        });
        return;
      }

      const maxFeeHex = signReq.maxFeePerGasHex ?? "";
      const tipHex = signReq.maxPriorityFeePerGasHex ?? "";
      if (tipHex !== "" && (!/^0x[0-9a-f]+$/i.test(tipHex) || !/^0x[0-9a-f]+$/i.test(maxFeeHex) || BigInt(tipHex) > BigInt(maxFeeHex))) {
        setStatus("Invalid signing session payload.", "error");
        await submitResult({ operationId: session.operationId, status: "error", providerName, errorCode: "invalid_session_payload" });
        return;
      }
      if (maxFeeHex !== "") {
        const validFee = /^0x[0-9a-f]+$/i.test(maxFeeHex);
        if (!validFee || BigInt(maxFeeHex) <= 0n) {
          setStatus("Invalid signing session payload.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "invalid_session_payload",
          });
          return;
        }
      }

      try {
        // RNS-25 guard: verify connected eth_accounts and eth_chainId immediately before signing.
        const guard = await verifyConnectedSignerAndChain(
          provider,
          signReq.from,
          targetChainId
        );
        if (!guard.ok) {
          setStatus(guard.statusText, "error");
          setDetail(guard.detailText);
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: guard.errorCode,
            errorMessage: guard.errorMessage,
          });
          return;
        }

        setStatus(`Waiting for ${providerName} transaction signature...`);
        setDetail("Confirm the reviewed transaction in your wallet extension.");
        // chainId lets the wallet refuse the send if its network changed after the guard.
        const txParam: Record<string, string> = {
          from: guard.address,
          to: signReq.to,
          value: signReq.valueHex,
          chainId: chainIdHexOf(targetChainId),
        };
        if (signReq.dataHex && signReq.dataHex !== "0x") {
          txParam.data = signReq.dataHex;
        }
        if (maxFeeHex !== "") {
          txParam.maxFeePerGas = maxFeeHex;
          if (tipHex !== "") txParam.maxPriorityFeePerGas = tipHex;
        }
        const txHashRaw = await safeRequest(provider, "eth_sendTransaction", [txParam]);
        if (!isTxHashHex(txHashRaw)) {
          setStatus("Wallet returned an invalid transaction hash.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "invalid_tx_hash",
          });
          return;
        }
        if (targetChainId === 421614) {
          try { await safeRequest(provider, "wallet_switchEthereumChain", [{ chainId: "0xaa36a7" }]); } catch { /* Transaction is already submitted. */ }
        }
        const accepted = await submitResult({
          operationId: session.operationId,
          status: "ok",
          address: guard.address,
          chainIdHex: guard.chainIdHex,
          txHash: txHashRaw,
          providerName,
        });
        if (accepted) {
          setStatus("Transaction submitted.", "ok");
          setDetail(
            `Reported transaction ${txHashRaw}. You may return to Access Layer and close this tab.`
          );
        }
      } catch (err) {
        const code = extractErrorCode(err);
        const message = walletErrorText(err);
        if (code === 4001) {
          setStatus("Transaction rejected in wallet.", "error");
          setDetail("No transaction was sent.");
          await submitResult({
            operationId: session.operationId,
            status: "rejected",
            providerName,
            errorCode: "4001",
            errorMessage: message,
          });
          return;
        }
        setStatus("Transaction signing failed.", "error");
        setDetail(
          message
            ? `The wallet reported: ${message}`
            : "Check your wallet extension and retry from Access Layer."
        );
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: code !== null ? String(code) : "sign_error",
          errorMessage: message,
        });
      }
      return;
    }

    if (session.kind === "sign_call") {
      const callReq = session.signCall;
      const targetChainId = session.targetChainId;
      if (!callReq || !preparedCall || !targetChainId) {
        await refuseCall("Invalid contract call session payload.", "invalid_session_payload");
        return;
      }
      if (!preparedCall.ok) {
        await refuseCall("Contract call did not match the reviewed plan step.", preparedCall.errorCode);
        return;
      }
      await sendReviewedCall(
        callReq.from,
        targetChainId,
        { to: callReq.to, value: callReq.valueHex, data: callReq.dataHex, gas: callReq.gasHex },
        "Confirm the contract call described above in your wallet extension."
      );
      return;
    }

    if (session.kind === "send_batch") {
      const batchReq = session.sendBatch;
      const targetChainId = session.targetChainId;
      const targetChainHex = session.targetChainHex;
      if (
        !batchReq ||
        !targetChainId ||
        !targetChainHex ||
        !Array.isArray(batchReq.calls) ||
        batchReq.calls.length < MIN_BATCH_CALLS ||
        batchReq.calls.length > MAX_BATCH_CALLS
      ) {
        setStatus("Invalid atomic batch session payload.", "error");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: "invalid_session_payload",
        });
        return;
      }

      // Independently decode and verify every constituent call and batch pairing against reviewed summaries.
      const callsValid = batchReq.calls.every((call) => verifyCallAgainstSummary(batchReq.from, call, targetChainId));
      if (!callsValid || !verifyBatchPairing(batchReq.calls, targetChainId)) {
        setStatus("One or more batch calls did not match reviewed summaries.", "error");
        setDetail("No wallet batch signature was requested.");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: "payload_summary_mismatch",
        });
        return;
      }

      const upgrade = batchReq.calls.every((c) => c.summary.kind === "upgrade");
      await sendAtomicCalls(batchReq.from, targetChainId, targetChainHex, batchReq.calls, upgrade ? {
        unsupportedStatus: "This wallet cannot switch to a smart account on this network.",
        unsupportedDetail: "Nothing was sent. The wallet reports no atomic batches here, so it offers no EIP-7702 upgrade.",
        waitingDetail: "Accept the switch to a smart account in your wallet extension, then confirm the batch. It sends nothing.",
        rejectedDetail: "The account was not switched.",
      } : {
        unsupportedStatus: "Atomic batching is not supported by this wallet on this network.",
        unsupportedDetail: "No transactions were sent. You can approve each payment individually.",
        waitingDetail: `Confirm the atomic batch of ${String(batchReq.calls.length)} payments in your wallet extension.`,
        rejectedDetail: "No payments in the batch were sent.",
      });
      return;
    }

    if (session.kind === "send_calls") {
      const callsReq = session.sendCalls;
      const targetChainId = session.targetChainId;
      const targetChainHex = session.targetChainHex;
      if (!callsReq || !preparedCalls || !targetChainId || !targetChainHex) {
        await refuseCall("Invalid contract call batch session payload.", "invalid_session_payload");
        return;
      }
      if (!preparedCalls.ok) {
        await refuseCall("Contract calls did not match the reviewed plan steps.", preparedCalls.errorCode);
        return;
      }
      await sendAtomicCalls(callsReq.from, targetChainId, targetChainHex, callsReq.calls, {
        unsupportedStatus: SEQUENTIAL_FALLBACK_TEXT,
        unsupportedDetail: "No transaction was sent from this page. Return to Access Layer to continue.",
        waitingDetail: `Confirm the ${String(callsReq.calls.length)} contract calls described above in your wallet extension.`,
        rejectedDetail: "No call in the batch was sent.",
      });
      return;
    }

    if (session.kind === "request_grant") {
      const grantReq = session.requestGrant;
      const targetChainId = session.targetChainId;
      const targetChainHex = session.targetChainHex;
      if (!grantReq || !targetChainId || !targetChainHex) {
        setStatus("Invalid permission grant session payload.", "error");
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: "invalid_session_payload",
        });
        return;
      }

      try {
        // RNS-25 guard: verify connected eth_accounts and eth_chainId before wallet_requestExecutionPermissions.
        const guard = await verifyConnectedSignerAndChain(
          provider,
          grantReq.from,
          targetChainId
        );
        if (!guard.ok) {
          setStatus(guard.statusText, "error");
          setDetail(guard.detailText);
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: guard.errorCode,
            errorMessage: guard.errorMessage,
          });
          return;
        }

        setStatus(`Waiting for ${providerName} ERC-7715 permission approval...`);
        setDetail("Review and confirm the delegated spending grant in your wallet extension.");

        const permData: Record<string, unknown> = { startTime: grantReq.startTime };
        if (grantReq.permissionType.endsWith("-allowance")) {
          permData.allowanceAmount = grantReq.allowanceHex;
        } else {
          permData.periodAmount = grantReq.periodAmountHex;
          permData.periodDuration = grantReq.periodSeconds;
        }
        if (grantReq.token) {
          permData.tokenAddress = grantReq.token;
        }
        if (grantReq.justification) {
          permData.justification = grantReq.justification;
        }

        const erc7715Req = {
          chainId: targetChainHex,
          from: grantReq.from,
          to: grantReq.sessionSigner,
          permission: {
            type: grantReq.permissionType,
            data: permData,
            isAdjustmentAllowed: false,
          },
          // An x402 budget (DA-51) has no payee: each payment's redelegation names one.
          rules: grantReq.x402 && grantReq.recipients.length === 0
            ? [{ type: "expiry", data: { timestamp: grantReq.expiry } }]
            : [
                { type: "expiry", data: { timestamp: grantReq.expiry } },
                { type: "payee", data: { addresses: grantReq.recipients } },
              ],
        };

        const grantResp = await safeRequest(
          provider,
          "wallet_requestExecutionPermissions",
          [erc7715Req]
        );
        if (!grantResp || typeof grantResp !== "object") {
          setStatus("Wallet returned an empty or invalid grant response.", "error");
          await submitResult({
            operationId: session.operationId,
            status: "error",
            providerName,
            errorCode: "invalid_grant_json",
          });
          return;
        }

        const accepted = await submitResult({
          operationId: session.operationId,
          status: "ok",
          address: guard.address,
          chainIdHex: guard.chainIdHex,
          rawGrantJson: grantResp,
          providerName,
        });
        if (accepted) {
          setStatus("Spending permission granted.", "ok");
          setDetail("You may return to Access Layer and close this tab.");
        }
      } catch (err) {
        const code = extractErrorCode(err);
        if (code === 4001) {
          setStatus("Permission grant rejected in wallet.", "error");
          setDetail("No delegated permission was created.");
          await submitResult({
            operationId: session.operationId,
            status: "rejected",
            providerName,
            errorCode: "4001",
          });
          return;
        }
        setStatus("Permission grant request failed.", "error");
        setDetail(grantFailureDetail(err, code));
        await submitResult({
          operationId: session.operationId,
          status: "error",
          providerName,
          errorCode: code !== null ? String(code) : "grant_error",
        });
      }
      return;
    }

    if (session.kind === "disable_grant") {
      const disableReq = session.disableGrant;
      const targetChainId = session.targetChainId;
      if (!disableReq || !preparedDisable || !targetChainId) {
        await refuseCall("Invalid revoke session payload.", "invalid_session_payload");
        return;
      }
      if (!preparedDisable.ok) {
        await refuseCall("Revoke request did not match the reviewed grant.", preparedDisable.errorCode);
        return;
      }
      await sendReviewedCall(
        disableReq.from,
        targetChainId,
        { to: disableReq.to, value: disableReq.valueHex, data: disableReq.dataHex, gas: disableReq.gasHex },
        "Confirm the revoke described above in your wallet extension."
      );
      return;
    }

    if (session.kind === "railgun" && session.railgun) {
      const guard = await verifyConnectedSignerAndChain(provider, session.railgun.from, session.railgun.chainId);
      if (!guard.ok) {
        setStatus(guard.statusText, "error");
        setDetail(guard.detailText);
        await submitResult({ operationId: session.operationId, status: "error", providerName, errorCode: guard.errorCode, errorMessage: guard.errorMessage });
        return;
      }
      const walletInfo = { address: guard.address, chainIdHex: guard.chainIdHex, providerName };
      if (session.railgun.action === "send") {
        await runRailgunSend((method, params) => safeRequest(provider, method, params), walletInfo);
        return;
      }
      await runRailgun((method, params) => safeRequest(provider, method, params), walletInfo);
      return;
    }

    setStatus("Unsupported wallet bridge operation.", "error");
    await submitResult({
      operationId: session.operationId,
      status: "error",
      providerName,
      errorCode: "unsupported_kind",
    });
  };

  if (discovered.length === 1 && discovered[0]) {
    await executeWithProvider(discovered[0]);
    return;
  }

  // Multiple EIP-6963 providers: render text-only picker using textContent (never HTML or icons).
  setStatus("Choose a wallet to continue.");
  setDetail("Select one of the detected browser wallet extensions below.");
  if (pickerEl && providerListEl) {
    pickerEl.hidden = false;
    for (const entry of discovered) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "provider-btn";

      const nameEl = document.createElement("span");
      nameEl.className = "provider-name";
      nameEl.textContent = sanitizeLabel(entry.info?.name, "Unnamed Wallet");

      const rdnsEl = document.createElement("span");
      rdnsEl.className = "provider-rdns";
      rdnsEl.textContent = sanitizeLabel(entry.info?.rdns, "unknown.rdns");

      btn.appendChild(nameEl);
      btn.appendChild(rdnsEl);
      btn.addEventListener("click", () => {
        for (const child of Array.from(providerListEl.querySelectorAll("button"))) {
          child.disabled = true;
        }
        void executeWithProvider(entry);
      });
      providerListEl.appendChild(btn);
    }
  }
}

if (typeof window !== "undefined" && typeof document !== "undefined") {
  try { startWalletBackground(); } catch {}
  void runBridge();
}
