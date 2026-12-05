import { useStore } from "../lib/store";
import { chooseContact, store } from "../state/app";
import { Button } from "../verity/Button";
import { ContactAvatar } from "../verity/ContactAvatar";

// ContactChoice asks which saved contact a name means. Go asks before it starts a turn, so
// nothing is sent until the user picks one of these buttons. Each button shows the full
// checksummed address, so two lookalike addresses never look the same.
export function ContactChoice({ conversationId }: { conversationId: string }) {
  const pending = useStore(store, (s) => s.contactChoice[conversationId]);
  const sending = useStore(store, (s) => !!s.sending[conversationId]);
  if (!pending) {
    return null;
  }
  const { choice } = pending;
  return (
    <section class="mini contact-choice" aria-label="Choose a contact">
      <p class="gexp contact-choice-question">
        Which contact is “{choice.mention}”? Nothing is sent until you choose.
      </p>
      <div class="contact-choice-options">
        {choice.options.map((option) => (
          <Button
            key={option.contactId}
            sm
            class="contact-choice-option"
            aria-label={`${option.label} (${option.address})`}
            disabled={sending}
            onClick={() => void chooseContact(conversationId, option.contactId)}
          >
            <ContactAvatar name={option.label} cls="sm" />
            {option.label} (<span class="mono">{option.address}</span>)
          </Button>
        ))}
        <Button sm variant="ghost" disabled={sending} onClick={() => void chooseContact(conversationId, "")}>
          Someone else
        </Button>
      </div>
    </section>
  );
}
