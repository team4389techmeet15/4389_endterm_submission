import type { IncomingPayment, PaymentReview } from "../bridge/api";

// Converts a review's decimal ETH amount to exact wei for comparison with the request.
function reviewWei(amount: string): string | null {
  const match = /^(0|[1-9][0-9]*)(?:\.([0-9]{1,18}))?$/.exec(amount);
  return match ? (BigInt(match[1]!) * 10n ** 18n + BigInt((match[2] ?? "").padEnd(18, "0"))).toString() : null;
}

// Allows automatic review only for the exact native transfer supplied by the card request.
export function matchesPaymentLink(review: PaymentReview, link: IncomingPayment): boolean {
  const leg = review.legs[0];
  return Date.now() < link.expiresAtMs && link.chainId === 11155111 && review.chainId === link.chainId &&
    review.legs.length === 1 && !!leg && leg.asset === "ETH" &&
    leg.to.toLowerCase() === link.to.toLowerCase() && reviewWei(leg.amount) === link.valueWei;
}
