import type { ConversationView, EventView } from "../../bridge/api";
import { canFollowUp, eventTone, followUpLabel } from "../../lib/events";
import { shortAddress } from "../../lib/format";
import { useStore } from "../../lib/store";
import { store, triggerFollowUp } from "../../state/app";
import { Button } from "../../ui/controls";

import { activities, paymentActivity } from "../paymentState";
import { PaymentMini } from "../PaymentActivity";

const noQuestions: never[] = [];

// One app event as a status line in the chat, in Go's words. The latest event of a payment also shows
// its compact card. A confirmed or reverted payment offers Follow up or Diagnose exactly when Go would start that turn.
export function EventNote({ conv, event }: { conv: ConversationView; event: EventView }) {
  const questions = useStore(store, (s) => s.questions[conv.id] ?? noQuestions);
  const sending = useStore(store, (s) => !!s.sending[conv.id]);
  const label = followUpLabel(event.kind);
  const payments = useStore(paymentActivity, (s) => s.conversationId === conv.id ? s.payments : null);
  const latest = useStore(store, (s) => (s.events[conv.id] ?? []).filter((e) => e.reviewId === event.reviewId).at(-1)?.id);
  const payment = latest === event.id && event.reviewId && !event.kind.startsWith("draft_")
    ? activities(payments).find((p) => p.reviewId === event.reviewId) ?? { reviewId: event.reviewId, state: event.kind, ...(event.txHash ? { txHash: event.txHash } : {}) }
    : undefined;
  return (
    <div class={`event-line event-${eventTone(event.kind)}${payment ? " payment-event" : ""}`} data-event={event.kind}>
      {payment && <PaymentMini payment={payment} conversationId={conv.id} />}
      <p class={payment ? "visually-hidden" : "event-text"} role="status">
        {event.text}
        {event.txHash && !event.text.includes(event.txHash) && <> · <span class="mono" title={event.txHash}>{shortAddress(event.txHash)}</span></>}
      </p>
      {label && canFollowUp(event, conv, questions, sending) && (
        <Button size="sm" onClick={() => void triggerFollowUp(conv.id, event.id)}>{label}</Button>
      )}
    </div>
  );
}
