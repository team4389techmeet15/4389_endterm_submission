import type {
  ConversationView,
  ModelConnectionView,
  Preset,
  SettingsView,
} from "../bridge/api";

export const SEPOLIA = 11155111;
export const ANVIL = 31337;

export const BASE_SEPOLIA = 84532;
export const OP_SEPOLIA = 11155420;
export const ARBITRUM_SEPOLIA = 421614;

export const l2Chains: ReadonlySet<number> = new Set([BASE_SEPOLIA, OP_SEPOLIA, ARBITRUM_SEPOLIA]);

// isL2Chain reports an L2 test network of the chain table (internal/core/chain.go).
export function isL2Chain(id: number | undefined): boolean {
  return id !== undefined && l2Chains.has(id);
}

export const supportedChains: ReadonlyArray<{ id: number; name: string }> = [
  { id: SEPOLIA, name: "Sepolia" },
  { id: ANVIL, name: "Anvil" },
  { id: BASE_SEPOLIA, name: "Base Sepolia" },
  { id: OP_SEPOLIA, name: "OP Sepolia" },
  { id: ARBITRUM_SEPOLIA, name: "Arbitrum Sepolia" },
];

export function chainName(id: number | undefined, reported?: string): string {
  if (id === undefined) {
    return "Unknown network";
  }
  const known = supportedChains.find((c) => c.id === id);
  if (known) {
    return known.name;
  }
  if (id === 1) {
    return "Ethereum Mainnet";
  }
  return reported && reported.length > 0 ? reported : `Chain ${id}`;
}

export function isSupportedChain(id: number | undefined): boolean {
  return supportedChains.some((c) => c.id === id);
}

export function shortAddress(addr: string): string {
  return addr.length > 14 ? `${addr.slice(0, 6)}…${addr.slice(-4)}` : addr;
}

export function hostOf(origin: string): string {
  try {
    return new URL(origin).host;
  } catch {
    return origin;
  }
}

const DAY = 86_400_000;

function startOfDay(ms: number): number {
  const d = new Date(ms);
  d.setHours(0, 0, 0, 0);
  return d.getTime();
}

export function relativeTime(ms: number, now = Date.now()): string {
  const diff = now - ms;
  if (diff < 60_000) {
    return "Now";
  }
  if (diff < 3_600_000) {
    return `${Math.floor(diff / 60_000)}m`;
  }
  if (ms >= startOfDay(now)) {
    return new Date(ms).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  }
  if (ms >= startOfDay(now) - DAY) {
    return "Yesterday";
  }
  if (diff < 7 * DAY) {
    return new Date(ms).toLocaleDateString([], { weekday: "short" });
  }
  return new Date(ms).toLocaleDateString([], { month: "short", day: "numeric" });
}

export type DateGroup = "Today" | "Previous 7 days" | "Older";

export function dateGroup(ms: number, now = Date.now()): DateGroup {
  if (ms >= startOfDay(now)) {
    return "Today";
  }
  if (ms >= startOfDay(now) - 7 * DAY) {
    return "Previous 7 days";
  }
  return "Older";
}

export function countdown(expiresAtMs: number, now = Date.now()): string {
  const s = Math.max(0, Math.round((expiresAtMs - now) / 1000));
  const m = Math.floor(s / 60);
  return `${m}:${String(s % 60).padStart(2, "0")}`;
}

export function presetName(preset: Preset | undefined): string {
  if (!preset) {
    return "Custom";
  }
  if (preset.id === "custom") {
    return "Custom";
  }
  return preset.displayName;
}

export function findPreset(settings: SettingsView | null, id: string): Preset | undefined {
  return settings?.presets.find((p) => p.id === id);
}

export interface Destination {
  hosted: boolean;
  // "Local" for loopback, otherwise the provider name.
  scope: string;
  provider: string;
  model: string;
  origin: string;
  connection: ModelConnectionView | undefined;
  remoteStreaming: boolean;
}

export function connectionProvider(
  settings: SettingsView | null,
  mc: ModelConnectionView
): string {
  const preset = findPreset(settings, mc.preset);
  if (!preset || preset.id === "custom") {
    return hostOf(mc.safeOrigin);
  }
  return presetName(preset);
}

export function describeConnection(
  settings: SettingsView | null,
  mc: ModelConnectionView
): Destination {
  const provider = connectionProvider(settings, mc);
  return {
    hosted: mc.isHosted,
    scope: mc.isHosted ? provider : "Local",
    provider,
    model: mc.modelId,
    origin: mc.safeOrigin,
    connection: mc,
    remoteStreaming: mc.isHosted && mc.streamEnabled,
  };
}

// Resolves what the composer should disclose for a conversation. Bound conversations use their
// original connection; unbound ones use the current default, matching Go's resolution order.
export function conversationDestination(
  settings: SettingsView | null,
  conv: ConversationView
): Destination | null {
  const connId = conv.originalConnectionId || (conv.readOnly ? undefined : settings?.defaultModelId);
  const mc = connId ? settings?.models.find((m) => m.id === connId) : undefined;
  if (mc && !conv.readOnly) {
    return describeConnection(settings, mc);
  }
  const label = conv.destinationLabel || "";
  if (!label) {
    return null;
  }
  const sep = label.indexOf(" · ");
  const origin = sep >= 0 ? label.slice(0, sep) : label;
  const model = sep >= 0 ? label.slice(sep + 3) : conv.modelId ?? "";
  const provider = mc ? connectionProvider(settings, mc) : hostOf(origin);
  return {
    hosted: conv.isHosted,
    scope: conv.isHosted ? provider : "Local",
    provider,
    model,
    origin,
    connection: mc,
    remoteStreaming: !!mc && mc.isHosted && mc.streamEnabled,
  };
}

export function newRequestId(): string {
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

export function titleFromMessage(text: string): string {
  const line = text.split("\n").find((l) => l.trim().length > 0) ?? "";
  const clean = line.replace(/[#*_`>]/g, "").replace(/\s+/g, " ").trim();
  if (clean.length <= 48) {
    return clean;
  }
  const cut = clean.slice(0, 48);
  const space = cut.lastIndexOf(" ");
  return `${space > 24 ? cut.slice(0, space) : cut}…`;
}

export function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

const WEI_PER_ETH = 1_000_000_000_000_000_000n;
const WEI_PER_GWEI = 1_000_000_000n;

function formatWeiUnit(wei: string, divisor: bigint, decimals: number, unit: string): string {
  const clean = wei.trim();
  if (!/^\d+$/.test(clean)) {
    return wei;
  }
  const value = BigInt(clean);
  const whole = value / divisor;
  const rem = value % divisor;
  if (rem === 0n) {
    return `${whole.toString()} ${unit}`;
  }
  const frac = rem.toString().padStart(decimals, "0").replace(/0+$/, "");
  return `${whole.toString()}.${frac} ${unit}`;
}

export function formatWeiETH(wei: string): string {
  return formatWeiUnit(wei, WEI_PER_ETH, 18, "ETH");
}

export function formatWeiGwei(wei: string): string {
  return formatWeiUnit(wei, WEI_PER_GWEI, 9, "gwei");
}

// The reference design's number and date formatters (Verity-app/Verity/index.html), kept to its output.
export const MON = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

// Formats a number with exactly d decimals and en-US grouping.
export function nf(n: number, d = 2): string {
  return (+n).toLocaleString("en-US", { minimumFractionDigits: d, maximumFractionDigits: d });
}

// Formats an ETH amount with up to d decimals and no trailing zeros.
export function eth(n: number, d = 4): string {
  const s = (+n).toFixed(d).replace(/0+$/, "").replace(/\.$/, "");
  return s === "-0" ? "0" : s;
}

export function usd(n: number): string {
  return "$" + nf(n);
}

// Formats a ratio as a signed percentage, with a minus sign for losses.
export function pct(n: number, d = 2): string {
  return (n >= 0 ? "+" : "−") + nf(Math.abs(n * 100), d) + "%";
}

// Shortens a hex address or hash; any other text (an ENS name) stays whole.
export function short(addr: string): string {
  return /^0x[0-9a-f]{10,}$/i.test(addr) ? addr.slice(0, 6) + "…" + addr.slice(-4) : addr;
}

export function dLong(d: Date): string {
  return `${MON[d.getMonth()]} ${d.getDate()}, ${d.getFullYear()}`;
}

export function dShort(d: Date): string {
  return `${MON[d.getMonth()]} ${d.getDate()}`;
}

export function tHM(d: Date): string {
  return d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
}

// Formats a duration in the reference's countdown style: "2d 3h", "3h 4m", "4m 05s", "5s" or "now".
export function dur(ms: number): string {
  if (ms <= 0) return "now";
  const s = Math.floor(ms / 1000);
  const d = Math.floor(s / 86400);
  const h = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  const x = s % 60;
  return d ? `${d}d ${h}h` : h ? `${h}h ${m}m` : m ? `${m}m ${String(x).padStart(2, "0")}s` : `${x}s`;
}

// Formats a signed amount as the reference's sgnUsd does: a plus or minus sign and two decimals.
export function sgnUsd(n: number): string {
  return (n >= 0 ? "+" : "−") + nf(Math.abs(n));
}

// Formats a date as YYYY-MM-DD in local time.
export function dIso(d: Date): string {
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
}

// Formats a date as DD-MM-YYYY in local time.
export function dDMY(d: Date): string {
  return `${String(d.getDate()).padStart(2, "0")}-${String(d.getMonth() + 1).padStart(2, "0")}-${d.getFullYear()}`;
}

// Adds non-negative decimal strings exactly, without floating point; "" when one is not a plain decimal.
export function addDecimals(values: string[]): string {
  const parts = values.map((v) => /^(\d+)(?:\.(\d+))?$/.exec(v.trim()));
  if (parts.some((p) => !p)) return "";
  const places = Math.max(0, ...parts.map((p) => (p?.[2] ?? "").length));
  const total = parts.reduce((sum, p) => sum + BigInt((p?.[1] ?? "") + (p?.[2] ?? "").padEnd(places, "0")), 0n);
  const digits = total.toString().padStart(places + 1, "0");
  const whole = digits.slice(0, digits.length - places);
  const frac = digits.slice(digits.length - places).replace(/0+$/, "");
  return frac ? `${whole}.${frac}` : whole;
}

// Groups the integer part of a decimal string with commas, as nf does, and keeps its decimals as written.
export function groupDecimal(value: string): string {
  const [whole = "", frac] = value.split(".");
  const grouped = whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  return frac ? `${grouped}.${frac}` : grouped;
}
