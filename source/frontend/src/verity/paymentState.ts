import type { PaymentList, PaymentReceipt, PendingPayment } from "../bridge/api";
import { addDecimals, formatWeiETH } from "../lib/format";
import { createStore } from "../lib/store";

export type PaymentActivity = PaymentReceipt | PendingPayment;
export const paymentActivity = createStore<{ conversationId: string; payments: PaymentList | null }>({ conversationId: "", payments: null });
export const paymentPane = createStore({ conversationId: "", open: false, reviewId: "", draftId: "" });

// Opens a tracked payment without preparing or signing another transaction.
export function openPayment(conversationId: string, reviewId: string): void {
  paymentPane.set({ conversationId, reviewId, open: true });
}

// Receipts supersede pending snapshots of the same review.
export function activities(payments: PaymentList | null): PaymentActivity[] {
  if (!payments) return [];
  return [...payments.pending.filter((p) => !payments.receipts.some((r) => r.reviewId === p.reviewId)), ...payments.receipts].sort((a, b) => (a.details?.updatedAtMs ?? 0) - (b.details?.updatedAtMs ?? 0));
}

// Maps verified tracker states to three milestones without optimistic timers. A successful
// receipt in one block counts as succeeded, as block explorers show it; the tracker keeps
// following the block for a reorg in the background.
export const PAYMENT_STEPS = ["Signed", "Submitted", "Succeeded"] as const;

export function paymentProgress(payment: PaymentActivity) {
  const state = "status" in payment ? payment.status : payment.state;
  const replaced = payment.outcome === "cancelled_in_wallet" || payment.outcome === "replaced_by_other";
  const success = !replaced && ["included", "succeeded", "final", "confirmed"].includes(state);
  const failed = replaced || ["reverted", "replaced", "dropped", "not_sent", "cancelled"].includes(state);
  const stage = success ? 3 : state === "submitted" || state === "reverted" ? 2 : payment.txHash ? 1 : 0;
  const label = replaced ? "Replaced" : success ? "Succeeded" : state === "reverted" ? "Reverted" : state === "not_sent" ? "Not sent" : failed ? state.charAt(0).toUpperCase() + state.slice(1) : state === "unknown" ? "Checking status" : payment.txHash ? "Submitted" : "Awaiting wallet";
  return { state, success, failed, stage, label };
}

// Adds native transfer value and the actual fee using integer wei arithmetic.
export function receiptTotal(receipt: PaymentReceipt): string | null {
  const legs = receipt.details?.transfer ? receipt.details.legs : [];
  if (!legs.length || legs.some((leg) => leg.asset !== "ETH")) return null;
  return nativeTotal(addDecimals(legs.map((leg) => leg.amount)), receipt.actualFeeWei);
}

// Formats a native transfer plus its fee without floating point rounding.
export function nativeTotal(amountETH: string, feeWei: string): string | null {
  if (!/^\d+(\.\d{1,18})?$/.test(amountETH) || !/^\d+$/.test(feeWei)) return null;
  const [whole, fraction = ""] = amountETH.split(".");
  const amount = BigInt(whole!) * 10n ** 18n + BigInt(fraction.padEnd(18, "0"));
  return formatWeiETH((amount + BigInt(feeWei)).toString());
}
