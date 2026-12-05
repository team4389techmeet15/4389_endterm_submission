import type { ActivityUSDQuote, ContactView, GetMemoryResponse, WatchActivityRow } from "../bridge/api";
import { addDecimals } from "../lib/format";

const ETH_TRANSFER_SYSTEM = "0xfffffffffffffffffffffffffffffffffffffffe";

export interface ContactActivityRow {
  id: string; asset: string; amount: string; incoming: boolean; state: string; time: number; hash?: string; chainId?: number; priceAsset?: string;
  // The other side, the app's name for it, and the network fee in wei of a sent transaction, when known.
  counterparty?: string; label?: string; feeWei?: string;
  // What DownloadStatement names the row by: the watcher row ID, or the app payment's transaction hash.
  watchId?: number; paymentTx?: string;
}

// Converts the watcher's integer token amount without losing token precision.
export function activityAmount(raw: string, decimals: number): string | null {
  if (!/^\d+$/.test(raw) || !Number.isInteger(decimals) || decimals < 0 || decimals > 36) return null;
  const digits = BigInt(raw).toString().padStart(decimals + 1, "0");
  return decimals ? `${digits.slice(0, -decimals)}.${digits.slice(-decimals)}`.replace(/\.?0+$/, "") : digits;
}

// Combines observed transfers and app payments, deduplicating their known transaction hashes.
export function contactActivity(contact: ContactView, activity: WatchActivityRow[], memory: GetMemoryResponse | null, chainId?: number): ContactActivityRow[] {
  return walletActivity(activity, memory, { chainId, paymentChainId: chainId, counterparty: contact.address });
}

export interface ActivityScope {
  // Only watcher rows of this network; every network when unset.
  chainId?: number | undefined;
  // The network of the app's payments: they are the active network's.
  paymentChainId?: number | undefined;
  counterparty?: string | undefined;
  // Network fees in wei of the app's payments, by lowercase transaction hash.
  paymentFees?: Map<string, string> | undefined;
}

// The wallet's transfers in and out, newest first. A transaction's fee goes on its first sent row.
export function walletActivity(activity: WatchActivityRow[], memory: GetMemoryResponse | null, scope: ActivityScope = {}): ContactActivityRow[] {
  const { chainId, paymentChainId, counterparty, paymentFees } = scope;
  const fees = new Map(activity.filter((row) => row.kind === "tx_sent" && row.feeWei).map((row) => [`${row.chainId}|${row.txHash.toLowerCase()}`, row.feeWei!]));
  const rows = activity.filter((row) => (chainId === undefined || row.chainId === chainId) && (!counterparty || row.counterparty.toLowerCase() === counterparty.toLowerCase()) && ["tx_sent", "tx_received", "token_sent", "token_received"].includes(row.kind));
  const nativeLogKey = (row: WatchActivityRow) => `${row.chainId}|${row.txHash.toLowerCase()}|${row.kind.endsWith("received")}|${row.amount.replace(/^0+(?=\d)/, "")}|${row.ok}|${row.flag}`;
  const nativeLogs = new Set(rows.filter((row) => row.token.toLowerCase() === ETH_TRANSFER_SYSTEM).map(nativeLogKey));
  const watched = rows.flatMap((row) => {
    const envelope = row.kind === "tx_sent" || row.kind === "tx_received";
    if (envelope && nativeLogs.has(nativeLogKey(row))) return [];
    const native = envelope || row.token.toLowerCase() === ETH_TRANSFER_SYSTEM;
    const amount = activityAmount(row.amount, native ? 18 : row.decimals);
    if (amount === null || amount === "0") return [];
    const incoming = row.kind.endsWith("received");
    const feeKey = `${row.chainId}|${row.txHash.toLowerCase()}`;
    const feeWei = incoming ? undefined : fees.get(feeKey);
    if (feeWei) fees.delete(feeKey);
    return [{ id: `${row.chainId}-${row.id}`, asset: native ? "ETH" : row.symbol || "Unknown token", amount, chainId: row.chainId, ...((native || row.priceAsset) ? { priceAsset: native ? "ETH" : row.priceAsset! } : {}), incoming, state: !row.ok ? "Failed" : row.flag ? "Flagged" : "Confirmed", time: row.createdMs, hash: row.txHash, counterparty: row.counterparty, ...(row.label ? { label: row.label } : {}), ...(feeWei ? { feeWei } : {}), watchId: row.id }];
  });
  const known = new Set(watched.filter((row) => !row.incoming && row.hash).map((row) => `${row.hash?.toLowerCase()}|${row.asset}|${row.amount}`));
  const sent = (memory?.recentPayments ?? []).filter((row) => (!counterparty || row.to.toLowerCase() === counterparty.toLowerCase()) && (!row.txHash || !known.has(`${row.txHash.toLowerCase()}|${row.asset}|${canonicalAmount(row.amount)}`))).map((row, i): ContactActivityRow => {
    const feeWei = row.txHash ? paymentFees?.get(row.txHash.toLowerCase()) : undefined;
    return {
      id: `payment-${i}`, asset: row.asset, amount: canonicalAmount(row.amount), ...(paymentChainId !== undefined ? { chainId: paymentChainId } : {}), ...(["ETH", "WETH"].includes(row.asset) ? { priceAsset: "ETH" } : {}), incoming: false, state: row.state === "confirmed" ? "Confirmed" : row.state, time: row.createdMs ?? Date.parse(`${row.date}T00:00:00Z`), ...(row.txHash ? { hash: row.txHash, paymentTx: row.txHash } : {}),
      counterparty: row.to, ...(row.label ? { label: row.label } : {}), ...(feeWei ? { feeWei } : {}),
    };
  });
  return [...watched, ...sent].sort((a, b) => b.time - a.time);
}

export function contactTotal(rows: ContactActivityRow[], incoming: boolean): string {
  const totals = new Map<string, string>();
  for (const row of rows) if (row.incoming === incoming && row.state === "Confirmed") totals.set(row.asset, addDecimals([totals.get(row.asset) ?? "0", row.amount]));
  return [...totals].map(([asset, amount]) => `${amount} ${asset}`).join(", ") || "0";
}

export function contactAgo(time: number): string {
  if (!Number.isFinite(time)) return "Unknown";
  const minutes = Math.max(1, Math.round((Date.now() - time) / 60000));
  return minutes < 60 ? `${minutes}m ago` : minutes < 1440 ? `${Math.round(minutes / 60)}h ago` : `${Math.round(minutes / 1440)}d ago`;
}

// Normalizes equivalent decimal amounts before matching observed transfers to payment history.
function canonicalAmount(amount: string): string {
  if (!/^\d+(?:\.\d+)?$/.test(amount)) return amount;
  const [whole, fraction = ""] = amount.split(".");
  const tail = fraction.replace(/0+$/, "");
  return `${BigInt(whole!)}${tail ? `.${tail}` : ""}`;
}

// Rounds an oracle valuation to cents using integer arithmetic and preserves tiny positive values.
export function contactUSD(row: ContactActivityRow, quote: ActivityUSDQuote | null): string | null {
  if (!quote || row.state !== "Confirmed" || row.chainId !== quote.chainId || row.priceAsset !== quote.asset) return null;
  const decimal = /^(\d{1,78})(?:\.(\d{1,36}))?$/;
  const amount = decimal.exec(row.amount), price = decimal.exec(quote.priceUSD);
  if (!amount || !price) return null;
  const units = BigInt(amount[1]! + (amount[2] ?? ""));
  const rate = BigInt(price[1]! + (price[2] ?? ""));
  if (rate <= 0n) return null;
  const divisor = 10n ** BigInt((amount[2]?.length ?? 0) + (price[2]?.length ?? 0));
  const product = units * rate;
  if (product > 0n && product * 100n < divisor) return "< $0.01";
  const cents = (product * 100n + divisor / 2n) / divisor;
  const whole = (cents / 100n).toString().replace(/\B(?=(\d{3})+(?!\d))/g, ",");
  return `$${whole}.${(cents % 100n).toString().padStart(2, "0")}`;
}
