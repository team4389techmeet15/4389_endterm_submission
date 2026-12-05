// Independent plain-TypeScript check of a disable_grant session (DA-05: zero viem;
// nothing shared with the Go decoder). It decodes DelegationManager.disableDelegation,
// re-encodes it canonically, and refuses any byte that differs. This module has no
// imports and no DOM access.

export interface GrantTerms {
  asset: string;
  amount: string;
  recipient: string;
  decimals: number;
  periodSeconds: number;
  expiresAt: number;
  x402?: boolean;
}

export interface SessionDisableGrant {
  from: string;
  to: string;
  valueHex: string;
  dataHex: string;
  gasHex: string;
  delegate: string;
  terms: GrantTerms;
}

export type PreparedDisable =
  | { ok: true; summary: string; detail: string; target: string }
  | { ok: false; errorCode: string };

// The MetaMask Delegation Framework v1.3.0 DelegationManager. Go keeps its own copy and
// a Go test checks this one against the registry.
export const DELEGATION_MANAGER = "0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3";

// disableDelegation((address,address,bytes32,(address,bytes,bytes)[],uint256,bytes))
const SELECTOR_DISABLE = "49934047";
const WORD = 64; // hex characters in one 32-byte word
const MAX_CAVEATS = 16;
const ZERO_ADDRESS = "0".repeat(40);
const MIN_GAS = 21_000n;
const MAX_GAS = 1n << 24n;
const MAX_TOKEN_DECIMALS = 77;
const MAX_UINT256 = (1n << 256n) - 1n;
const SYMBOL_FORM = /^[A-Za-z0-9]{1,16}$/;
const X402_ENFORCERS = [
  "474e3ae7e169e940607cc624da8a15eb120139ab", // ERC20PeriodTransferEnforcer
  "92bf12322527caa612fd31a0e810472bbb106a8f", // ValueLteEnforcer
  "1046bb45c8d673d4ea75321280db34899413c069", // TimestampEnforcer
  "de4f2fac4b3d87a1d9953ca5fc09fca7f366254f", // NonceEnforcer
];

interface Caveat {
  enforcer: string;
  terms: string;
  args: string;
}

interface Delegation {
  delegate: string;
  delegator: string;
  authority: string;
  caveats: Caveat[];
  salt: string;
  signature: string;
}

// Lowercase 40 hex characters for a 0x-prefixed address, or null.
function addressHex(raw: unknown): string | null {
  return typeof raw === "string" && /^0x[0-9a-fA-F]{40}$/.test(raw) ? raw.slice(2).toLowerCase() : null;
}

function quantity(raw: unknown): bigint | null {
  return typeof raw === "string" && /^0x(?:0|[1-9a-fA-F][0-9a-fA-F]{0,63})$/.test(raw) ? BigInt(raw) : null;
}

// Reads 32-byte words of hex calldata by byte offset, like the Go abiReader.
class Reader {
  constructor(private readonly hex: string) {}

  get byteLength(): number {
    return this.hex.length / 2;
  }

  word(at: number): string | null {
    if (!Number.isSafeInteger(at) || at < 0 || (at + 32) * 2 > this.hex.length) {
      return null;
    }
    return this.hex.slice(at * 2, at * 2 + WORD);
  }

  // A length or offset: it may not point past the end of the data.
  small(at: number): number | null {
    const w = this.word(at);
    if (w === null) {
      return null;
    }
    const v = BigInt("0x" + w);
    return v > BigInt(this.byteLength) ? null : Number(v);
  }

  address(at: number): string | null {
    const w = this.word(at);
    return w === null || w.slice(0, 24) !== "0".repeat(24) ? null : w.slice(24);
  }

  bytesAt(at: number): string | null {
    const n = this.small(at);
    if (n === null || at + 32 + n > this.byteLength) {
      return null;
    }
    return this.hex.slice((at + 32) * 2, (at + 32 + n) * 2);
  }

  array(at: number, maxN: number): number[] | null {
    const n = this.small(at);
    if (n === null || n > maxN) {
      return null;
    }
    const base = at + 32;
    const starts: number[] = [];
    for (let i = 0; i < n; i++) {
      const off = this.small(base + i * 32);
      if (off === null) {
        return null;
      }
      starts.push(base + off);
    }
    return starts;
  }
}

function readDelegation(r: Reader, at: number): Delegation | null {
  const delegate = r.address(at);
  const delegator = r.address(at + 32);
  const authority = r.word(at + 64);
  const caveatsOff = r.small(at + 96);
  const salt = r.word(at + 128);
  const signatureOff = r.small(at + 160);
  if (delegate === null || delegator === null || authority === null || caveatsOff === null || salt === null || signatureOff === null) {
    return null;
  }
  const signature = r.bytesAt(at + signatureOff);
  const starts = r.array(at + caveatsOff, MAX_CAVEATS);
  if (signature === null || starts === null) {
    return null;
  }
  const caveats: Caveat[] = [];
  for (const s of starts) {
    const enforcer = r.address(s);
    const termsOff = r.small(s + 32);
    const argsOff = r.small(s + 64);
    if (enforcer === null || termsOff === null || argsOff === null) {
      return null;
    }
    const terms = r.bytesAt(s + termsOff);
    const args = r.bytesAt(s + argsOff);
    if (terms === null || args === null) {
      return null;
    }
    caveats.push({ enforcer, terms, args });
  }
  return { delegate, delegator, authority, caveats, salt, signature };
}

function encInt(n: number): string {
  return n.toString(16).padStart(WORD, "0");
}

function encBytes(b: string): string {
  const pad = (WORD - (b.length % WORD)) % WORD;
  return encInt(b.length / 2) + b + "0".repeat(pad);
}

// A null tail is a static head; any other tail is a dynamic part behind an offset.
function encTuple(heads: (string | null)[], tails: (string | null)[]): string {
  let head = "";
  let tail = "";
  const size = 32 * heads.length;
  heads.forEach((h, i) => {
    const t = tails[i];
    if (t === null || t === undefined) {
      head += h ?? "";
      return;
    }
    head += encInt(size + tail.length / 2);
    tail += t;
  });
  return head + tail;
}

function encArray(elems: string[]): string {
  return encInt(elems.length) + encTuple(elems.map(() => null), elems);
}

function encDelegation(d: Delegation): string {
  const caveats = d.caveats.map((c) => encTuple(["0".repeat(24) + c.enforcer, null, null], [null, encBytes(c.terms), encBytes(c.args)]));
  return encTuple(
    ["0".repeat(24) + d.delegate, "0".repeat(24) + d.delegator, d.authority, null, d.salt, null],
    [null, null, null, encArray(caveats), null, encBytes(d.signature)]
  );
}

// Decodes disableDelegation and accepts only its exact canonical ABI encoding.
function decodeDisable(dataHex: unknown): Delegation | null {
  if (typeof dataHex !== "string" || !/^0x(?:[0-9a-fA-F]{2})+$/.test(dataHex)) {
    return null;
  }
  const data = dataHex.slice(2).toLowerCase();
  if (data.slice(0, 8) !== SELECTOR_DISABLE) {
    return null;
  }
  const r = new Reader(data.slice(8));
  const off = r.small(0);
  const d = off === null ? null : readDelegation(r, off);
  if (d === null || SELECTOR_DISABLE + encTuple([null], [encDelegation(d)]) !== data) {
    return null;
  }
  return d;
}

function formatUnits(value: bigint, decimals: number): string {
  const base = 10n ** BigInt(decimals);
  const fraction = (value % base).toString().padStart(decimals, "0").replace(/0+$/, "");
  const whole = (value / base).toString();
  return fraction === "" ? whole : `${whole}.${fraction}`;
}

function count(n: number, unit: string): string {
  return `${String(n)} ${unit}${n === 1 ? "" : "s"}`;
}

function period(seconds: number): string {
  if (seconds === 0) {
    return "in total";
  }
  for (const [size, unit] of [
    [86400, "day"],
    [3600, "hour"],
    [60, "minute"],
  ] as const) {
    if (seconds % size === 0) {
      return `every ${count(seconds / size, unit)}`;
    }
  }
  return `every ${count(seconds, "second")}`;
}

function utcTime(unixSeconds: number): string {
  return new Date(unixSeconds * 1000).toISOString().replace("T", " ").replace(".000Z", " UTC");
}

// An x402 root delegation has the periodic token, value, lifetime and nonce caveats.
function matchesX402Budget(d: Delegation, amount: bigint, periodSeconds: number, expiresAt: number): boolean {
  if (d.delegate === ZERO_ADDRESS || d.delegate === d.delegator || d.authority !== "f".repeat(WORD) ||
      d.caveats.length !== X402_ENFORCERS.length || d.caveats.some((c, i) => c.enforcer !== X402_ENFORCERS[i] || c.args !== "")) {
    return false;
  }
  const [spend, value, timestamp, nonce] = d.caveats;
  if (!spend || !value || !timestamp || !nonce || spend.terms.length !== 40 + 3 * WORD ||
      value.terms !== "0".repeat(WORD) || timestamp.terms.length !== WORD || nonce.terms.length !== WORD) {
    return false;
  }
  const token = spend.terms.slice(0, 40);
  const amountWord = BigInt("0x" + spend.terms.slice(40, 40 + WORD));
  const periodWord = BigInt("0x" + spend.terms.slice(40 + WORD, 40 + 2 * WORD));
  const start = BigInt("0x" + spend.terms.slice(40 + 2 * WORD));
  const expiry = BigInt(expiresAt);
  return token !== ZERO_ADDRESS && token !== d.delegate && token !== d.delegator &&
    amountWord === amount && periodWord === BigInt(periodSeconds) && start > 0n && start < expiry &&
    BigInt("0x" + timestamp.terms) === expiry;
}

// Terms show the grant as described by Go. The page checks x402 budget terms against the call.
function describeTerms(t: GrantTerms, d: Delegation): string | null {
  if (t === null || typeof t !== "object") {
    return null;
  }
  const amount =
    typeof t.amount === "string" && /^[1-9][0-9]{0,77}$/.test(t.amount) && BigInt(t.amount) <= MAX_UINT256
      ? BigInt(t.amount)
      : null;
  const { asset, decimals, periodSeconds, expiresAt } = t;
  if (
    typeof asset !== "string" ||
    !SYMBOL_FORM.test(asset) ||
    amount === null ||
    (t.x402 !== undefined && typeof t.x402 !== "boolean") ||
    !Number.isInteger(decimals) ||
    decimals < 0 ||
    decimals > MAX_TOKEN_DECIMALS ||
    (asset.toUpperCase() === "ETH" && decimals !== 18) ||
    !Number.isSafeInteger(periodSeconds) ||
    periodSeconds < 0 ||
    !Number.isSafeInteger(expiresAt) ||
    expiresAt <= 0
  ) {
    return null;
  }
  let purpose: string;
  if (t.x402) {
    const maxDateSeconds = 8_640_000_000_000;
    if (t.recipient !== "" || asset.toUpperCase() === "ETH" || periodSeconds === 0 || expiresAt > maxDateSeconds ||
        !matchesX402Budget(d, amount, periodSeconds, expiresAt)) {
      return null;
    }
    purpose = "for x402 payments";
  } else {
    const recipient = addressHex(t.recipient);
    if (recipient === null || recipient === ZERO_ADDRESS || recipient === d.delegator) {
      return null;
    }
    purpose = `to ${t.recipient}`;
  }
  return `Terms from Access Layer: up to ${formatUnits(amount, decimals)} ${asset} ${period(periodSeconds)} ${purpose}, until ${utcTime(expiresAt)}.`;
}

// Checks every field of a disable_grant session before any wallet RPC: the target is the
// page's own DelegationManager constant, the value is zero, the calldata is a canonical
// disableDelegation of a delegation whose delegator is the sender, and the gas hint is
// in range. The guard that follows requires the connected account to be the sender.
export function prepareDisableGrant(s: SessionDisableGrant): PreparedDisable {
  const from = s === null || typeof s !== "object" ? null : addressHex(s.from);
  if (s === null || typeof s !== "object" || from === null || from === ZERO_ADDRESS) {
    return { ok: false, errorCode: "invalid_session_payload" };
  }
  if (addressHex(s.to) !== DELEGATION_MANAGER.slice(2).toLowerCase()) {
    return { ok: false, errorCode: "disable_target_mismatch" };
  }
  if (s.valueHex !== "0x0") {
    return { ok: false, errorCode: "disable_value_nonzero" };
  }
  const d = decodeDisable(s.dataHex);
  if (d === null) {
    return { ok: false, errorCode: "calldata_not_canonical" };
  }
  if (d.delegator !== from) {
    return { ok: false, errorCode: "delegator_not_sender" };
  }
  const gas = quantity(s.gasHex);
  if (gas === null || gas < MIN_GAS || gas > MAX_GAS) {
    return { ok: false, errorCode: "invalid_gas_hint" };
  }
  if (addressHex(s.delegate) !== d.delegate) {
    return { ok: false, errorCode: "payload_view_mismatch" };
  }
  const detail = describeTerms(s.terms, d);
  if (detail === null) {
    return { ok: false, errorCode: "invalid_grant_terms" };
  }
  return {
    ok: true,
    summary: `Revoke the ${s.terms.x402 ? "x402 budget" : "spending permission"} you gave to session key ${s.delegate}`,
    detail,
    target: `DelegationManager ${DELEGATION_MANAGER}`,
  };
}
