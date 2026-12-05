import { useState } from "preact/hooks";
import type { QuestionView } from "../bridge/api";
import { useStore } from "../lib/store";
import { answerQuestion, sendMessage, store } from "../state/app";
import { Button } from "../ui/controls";

const valuePlaceholder: Record<string, string> = {
  address: "Address",
  name: "Name",
  amount: "Amount",
  text: "Answer",
};

const closedCopy: Record<string, string> = {
  declined: "You cancelled this question.",
  superseded: "This question closed without an answer.",
  closed: "This question closed when the reply ended.",
};

// QuestionCard shows a question the model asked. An option that names a contact, address, name
// or amount (fromVault) shows the value Go holds for it, never the model's words, and a value
// from outside your own messages carries an External badge. Any other option is the model's own
// text, or Yes or No, shown as plain text with no badge, so it never reads as a checked value.
// A click sends only the option's index. A value question takes typed text, which Go screens
// like any message, and the message box answers the question too.
export function QuestionCard({
  conversationId,
  question,
  readOnly,
}: {
  conversationId: string;
  question: QuestionView;
  readOnly: boolean;
}) {
  const sending = useStore(store, (s) => !!s.sending[conversationId]);
  const generating = useStore(store, (s) => !!s.conversations.find((c) => c.id === conversationId)?.activeTurn);
  const [value, setValue] = useState("");
  const open = question.status === "open";
  const disabled = !open || readOnly || sending || generating;

  function submitValue(e: Event): void {
    e.preventDefault();
    const text = value.trim();
    if (!text || disabled) {
      return;
    }
    void sendMessage(conversationId, text).then((ok) => {
      if (ok) {
        setValue("");
      }
    });
  }

  let outcome: string | null = null;
  if (!open) {
    if (question.status === "answered") {
      outcome = question.typed ? "You answered in a message." : null;
    } else {
      outcome = closedCopy[question.status] ?? null;
    }
  }

  return (
    <section class={`mini question-card${open ? "" : " is-closed"}`} aria-label="Question from the assistant">
      <p class="question-text">{question.text}</p>
      {question.options.length > 0 && (
        <div class="question-options" role="group" aria-label="Answers">
          {question.options.map((option, i) => (
            <Button
              key={i}
              size="sm"
              class={`question-option${option.fromVault ? "" : " is-text"}${question.chosen === i ? " is-chosen" : ""}`}
              disabled={disabled}
              aria-pressed={question.chosen === i ? "true" : undefined}
              onClick={() => void answerQuestion(conversationId, question.id, i)}
            >
              {option.label}
              {option.fromVault && option.external && (
                <span
                  class="badge badge-warning question-external"
                  title="This value came from outside your own messages, such as a web page or a chain read."
                >
                  External
                </span>
              )}
            </Button>
          ))}
        </div>
      )}
      {open && question.kind === "value" && (
        <form class="question-value" onSubmit={submitValue}>
          <label class="visually-hidden" for={`question-${question.id}`}>
            Your answer
          </label>
          <input
            id={`question-${question.id}`}
            class="question-input"
            value={value}
            placeholder={valuePlaceholder[question.valueType ?? "text"] ?? "Answer"}
            disabled={disabled}
            onInput={(e) => setValue((e.currentTarget as HTMLInputElement).value)}
          />
          <Button size="sm" variant="primary" type="submit" disabled={disabled || !value.trim()}>
            Send answer
          </Button>
        </form>
      )}
      {open && !readOnly ? (
        <div class="question-footer">
          <p class="question-hint">You can also type your answer in the message box.</p>
          <Button
            size="sm"
            variant="quiet"
            disabled={disabled}
            onClick={() => void answerQuestion(conversationId, question.id, "cancel")}
          >
            Cancel question
          </Button>
        </div>
      ) : (
        outcome && <p class="msg-meta question-outcome">{outcome}</p>
      )}
    </section>
  );
}
