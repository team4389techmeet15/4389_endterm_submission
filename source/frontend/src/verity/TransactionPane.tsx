import { useLayoutEffect, useRef } from "preact/hooks";
import { useStore } from "../lib/store";
import { PaymentView } from "../views/PaymentView";

import { activities, paymentActivity, paymentPane } from "./paymentState";
import { PaymentDetail, PaymentStatus } from "./PaymentActivity";
export { paymentPane } from "./paymentState";

// Keeps the existing payment review flow in the reference's docked pane.
export function TransactionPane({ conversationId }: { conversationId: string }) {
  const open = useStore(paymentPane, (s) => s.conversationId === conversationId && s.open);
  const reviewId = useStore(paymentPane, (s) => s.conversationId === conversationId ? s.reviewId : "");
  const payments = useStore(paymentActivity, (s) => s.conversationId === conversationId ? s.payments : null);
  const awaitingReview = payments?.proposals.some((p) => p.kind === "admit" || p.kind === "call");
  const paymentCount = (payments?.proposals ?? []).filter((p) => p.kind === "admit" && p.mode !== "explain").reduce((n, p) => n + (p.calls?.length || 1), 0);
  const selected = activities(payments).find((p) => p.reviewId === reviewId);
  const signature = useRef("");
  const heading = useRef<HTMLButtonElement>(null);

  useLayoutEffect(() => {
    if (open) heading.current?.focus({ preventScroll: true });
  }, [open]);

  function close(): void {
    const trigger = document.querySelector<HTMLButtonElement>(".txmini.on, .payment-tray-open");
    paymentPane.set({ open: false });
    trigger?.focus({ preventScroll: true });
  }

  function draftsChanged(ids: string[]): void {
    const next = ids.join("|");
    if (next && next !== signature.current) paymentPane.set({ conversationId, open: true, reviewId: "", draftId: ids[0] ?? "" });
    signature.current = next;
  }

  return (
    <aside class="xpane" id="xpane" aria-label="Payment review" aria-hidden={!open} inert={!open}
      onKeyDown={(e) => {
        if (e.key === "Escape" && open && !e.defaultPrevented && !document.querySelector("dialog[open]") && !(e.target instanceof Element && e.target.closest("dialog"))) {
          e.preventDefault();
          e.stopPropagation();
          close();
        }
      }}>
      <div class="xp-in">
        <div class="xp-h"><span>{selected ? (selected.details?.allowance || selected.details?.grantId) ? "Allowance payment" : "Payment" : awaitingReview ? paymentCount > 1 ? `Review ${paymentCount} payments` : paymentCount === 0 ? "Review transaction" : "Review transfer" : "Payment review"}</span><span class="sp" />{selected ? <PaymentStatus payment={selected} /> : awaitingReview ? <span class="pill wait">Awaiting approval</span> : null}<button type="button" class="xbtn" ref={heading} aria-label="Close payment review" onClick={close}>×</button></div>
        <div class="xp-b">
          {selected && <PaymentDetail key={selected.reviewId} payment={selected} conversationId={conversationId} />}
          {/* A sent payment's details must not hide a draft that still waits for review. */}
          {selected && awaitingReview && <button type="button" class="btn payment-history-link" onClick={() => paymentPane.set({ conversationId, open: true, reviewId: "" })}>Review the draft that is still open</button>}
          <div hidden={!!selected} inert={!!selected}><PaymentView conversationId={conversationId} onDraftsChange={draftsChanged} onPaymentsChange={(result) => {
            const previous = paymentActivity.get();
            const before = previous.conversationId === conversationId ? activities(previous.payments) : null;
            paymentActivity.set({ conversationId, payments: result });
            const fresh = before && activities(result).filter((p) => !before.some((old) => old.reviewId === p.reviewId)).at(-1);
            if (fresh) paymentPane.set({ conversationId, reviewId: fresh.reviewId, open: true });
          }} /></div>
          {!selected && !awaitingReview && activities(payments).length === 0 && <p class="payment-empty">Payment drafts and receipts appear here when you send a payment.</p>}
          {!selected && activities(payments).map((payment) => <button type="button" class="btn payment-history-link" key={payment.reviewId} onClick={() => paymentPane.set({ conversationId, open: true, reviewId: payment.reviewId })}>View payment · {payment.txHash?.slice(0, 10) || payment.reviewId.slice(0, 10)}</button>)}
        </div>
      </div>
    </aside>
  );
}
