import type { ConversationView, EventKind, EventView, MessageView, QuestionView } from "../bridge/api";

// Where the status lines of app events go in a chat: those recorded before the first turn come
// first, and every other one follows the turn it was recorded after. That turn's assistant
// message has seq afterTurnSeq + 1, since a turn's user message (seq = turn_seq) and its
// assistant message are written together. An event follows the last loaded message at or
// before that seq.
export interface PlacedEvents {
  before: EventView[];
  after: Map<number, EventView[]>;
}

export function placeEvents(messages: readonly MessageView[], events: readonly EventView[]): PlacedEvents {
  const placed: PlacedEvents = { before: [], after: new Map() };
  for (const e of events) {
    const anchor = e.afterTurnSeq === 0 ? 0 : e.afterTurnSeq + 1;
    let at: MessageView | undefined;
    for (const m of messages) {
      if (m.seq > anchor) {
        break;
      }
      at = m;
    }
    if (!at) {
      placed.before.push(e);
      continue;
    }
    placed.after.set(at.id, [...(placed.after.get(at.id) ?? []), e]);
  }
  return placed;
}

// The button of a settlement line: Diagnose a reverted payment, Follow up on a confirmed one.
export function followUpLabel(kind: EventKind): string | null {
  switch (kind) {
    case "reverted":
      return "Diagnose";
    case "confirmed":
      return "Follow up";
    default:
      return null;
  }
}

// canFollowUp says whether the page offers the follow-up of an event: exactly when Go's
// TriggerEventFollowUp would start it. Go needs an event that never had a follow-up and is not
// waiting for one (followUpAllowed), no running turn, no question row that is still open
// (a question shown as closed is open in Go until the next turn starts), and a conversation
// that is not read-only.
export function canFollowUp(
  event: EventView,
  conv: Pick<ConversationView, "readOnly" | "activeTurn">,
  questions: readonly QuestionView[],
  sending: boolean
): boolean {
  return (
    followUpLabel(event.kind) !== null &&
    event.followUpAllowed &&
    !conv.readOnly &&
    !conv.activeTurn &&
    !sending &&
    !questions.some((q) => q.status === "open" || q.status === "closed")
  );
}

// The tone of a status line.
export function eventTone(kind: EventKind): "success" | "warning" | "neutral" {
  switch (kind) {
    case "confirmed":
      return "success";
    case "reverted":
    case "not_sent":
    case "replaced":
    case "dropped":
    case "draft_expired":
      return "warning";
    default:
      return "neutral";
  }
}
