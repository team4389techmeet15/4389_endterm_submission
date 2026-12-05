import type { AllowanceOffer, PaymentReview, UnsentAllowancePayment } from "../bridge/api";

// Codes of a check before a native dialog that a fresh simulation of the same drafts can clear.
export const refreshCodes = new Set(["review_expired", "review_changed", "nonce_changed"]);

// What the payment view does when Go refuses a "Use allowance" click: offer "Refresh
// simulation" as the wallet path does, withdraw an offer Go no longer makes, or show the error.
export type AllowanceRefusal = "refresh" | "withdraw" | "show";

export function allowanceRefusal(code: string): AllowanceRefusal {
  if (refreshCodes.has(code)) return "refresh";
  if (code === "allowance_unavailable" || code === "grant_revoking" || code === "unresolved_broadcast") return "withdraw";
  return "show";
}

// The card shows the button only for Go's offer on a review that can still be acted on.
export function canUseAllowance(review: PaymentReview, busy: boolean, stale: boolean, now: number): boolean {
  return !!review.allowance && !busy && !stale && now < review.expiresAtMs;
}

// The offer's line on the card, from Go's typed fields only.
export function allowanceText(offer: AllowanceOffer): string {
  const until = new Date(offer.expiresAt * 1000).toISOString().slice(0, 10);
  return `Your allowance can pay this draft: ${offer.remaining} ${offer.asset} left, until ${until}. ` +
    `Its session key sends the payment and pays at most ${offer.maxFeeEth} ETH in network fees.`;
}

// The toast after Go answers "Use allowance" or "Retry sending". Only "submitted" means that a
// node acknowledged the transaction.
export function allowanceResultText(status: string): string {
  return status === "submitted"
    ? "Allowance payment sent. Its status shows in the chat."
    : "Allowance payment signed, but the network did not confirm that it received it. It may still arrive. You can retry sending it.";
}

// The line of an allowance payment that no node acknowledged.
export function unsentAllowanceText(p: UnsentAllowancePayment): string {
  return `The allowance payment of draft ${p.ref} is signed, but the network did not confirm that it received it. ` +
    "It may still arrive. Retry sending sends the same signed transaction again and never signs a new one.";
}
