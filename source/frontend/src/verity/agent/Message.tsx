import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type MessageView } from "../../bridge/api";
import { describeError, type ErrorCopy } from "../../lib/errors";
import { short, type Destination } from "../../lib/format";
import { useStore } from "../../lib/store";
import { Markdown } from "../../markdown/Markdown";
import { confirmPaymentOffer, dismissPaymentOffer, openSettings, payExternalAddress, restoreToComposer, store, type TurnError } from "../../state/app";
import { Button } from "../../ui/controls";
import { IconError, IconWarning } from "../../ui/icons";
import { ActionRecordView, RecordButton } from "../../views/ActionRecordView";
import { ClearerCopyNotice, DocumentChip } from "../../views/DocumentViews";
import { copyText } from "../copy";
import { ICopy, LogoMark, Svg } from "../icons";
import { RailgunSyncCard } from "./RailgunSyncCard";
import { stepsFromTrace, ToolSteps, useToolSteps, type ToolStep } from "./ToolSteps";

const ADDRESS = /\b(0x[0-9a-fA-F]{40}|[a-z0-9-]{2,}\.eth)\b/gi;

// The reference's chipify: an address or ENS name in text becomes a copy chip.
function Chipified({ text }: { text: string }) {
  const parts: (string | { addr: string })[] = [];
  let at = 0;
  for (const m of text.matchAll(ADDRESS)) {
    parts.push(text.slice(at, m.index), { addr: m[0] });
    at = m.index + m[0].length;
  }
  parts.push(text.slice(at));
  return (
    <>
      {parts.map((p, i) =>
        typeof p === "string" ? (
          p
        ) : (
          <button key={i} type="button" class="achip" data-copy={p.addr} title={`Copy ${p.addr}`} onClick={() => void copyText(p.addr, "Address copied")}>
            <i />
            {short(p.addr)}
          </button>
        ),
      )}
    </>
  );
}

function SentDocuments({ conversationId, turnId }: { conversationId: string; turnId: string }) {
  const docs = useStore(store, (s) => s.documents[conversationId]);
  const sent = (docs ?? []).filter((d) => d.turnId === turnId);
  if (sent.length === 0) return null;
  return (
    <>
      <div class="doc-chips">
        {sent.map((d) => <DocumentChip key={d.id} doc={d} removable={false} />)}
      </div>
      {sent.map((d) => <ClearerCopyNotice key={`clearer-${d.id}`} doc={d} />)}
    </>
  );
}

// A trigger turn has a system line and an empty reply; a card click starts a user turn with no text.
// An attachment-only turn has empty text but attached documents and still draws a bubble.
function UserMessage({ message }: { message: MessageView }) {
  const docs = useStore(store, (s) => s.documents[message.conversationId]);
  const hasSentDocs = (docs ?? []).some((d) => d.turnId === message.turnId);
  if (message.text === "" && !hasSentDocs) return null;
  return (
    <div class="m-u" data-mid={message.id}>
      <SentDocuments conversationId={message.conversationId} turnId={message.turnId} />
      {message.text !== "" && <div class="user-text"><Chipified text={message.text} /></div>}
    </div>
  );
}

// Failure copy for an errored or interrupted reply, with the safe words Go sent where it sent them.
function failureOf(message: MessageView, turnError: TurnError | undefined, destination: Destination | null): ErrorCopy | null {
  if (message.status !== "error" && message.status !== "interrupted") return null;
  if (turnError) return describeError(turnError.code, turnError.message, { origin: destination?.origin ?? "", hosted: destination?.hosted ?? false });
  return { title: message.status === "interrupted" ? "The reply was interrupted before it finished." : "The reply failed." };
}

function Failure({ message, copy, retryText }: { message: MessageView; copy: ErrorCopy; retryText: string | null }) {
  return (
    <div class={`msg-failure ${message.status === "error" ? "is-error" : "is-warning"}`}>
      <span class="msg-failure-icon">{message.status === "error" ? <IconError size={14} /> : <IconWarning size={14} />}</span>
      <div class="msg-failure-body">
        <p class="msg-failure-title">{copy.title}</p>
        {copy.detail && <p class="msg-failure-detail">{copy.detail}</p>}
      </div>
      <div class="msg-failure-actions">
        {copy.action === "settings" && (
          <Button size="sm" variant="quiet" onClick={() => openSettings(copy.section)}>Open Settings</Button>
        )}
        {retryText && (
          <Button size="sm" variant="secondary" onClick={() => restoreToComposer(message.conversationId, retryText)}>Edit and resend</Button>
        )}
      </div>
    </div>
  );
}

const REDO_ICON = (
  <Svg size={14}>
    <path d="M13 3v3.5H9.5" />
    <path d="M12.6 6.5A5 5 0 1 0 13 10" />
  </Svg>
);

// The reference's paintActs: Copy, and Retry on the last reply. Retry puts the typed text back in the message box, so nothing is sent twice by accident.
function MessageActions({ message, retryText }: { message: MessageView; retryText: string | null }) {
  return (
    <div class="macts">
      <button type="button" data-ma="copy" onClick={() => void copyText(message.text, "Reply copied")}><ICopy />Copy</button>
      {retryText && (
        <button type="button" data-ma="redo" onClick={() => restoreToComposer(message.conversationId, retryText)}>{REDO_ICON}Retry</button>
      )}
    </div>
  );
}

interface AssistantProps {
  message: MessageView;
  previous: MessageView | undefined;
  isLatest: boolean;
  turnError: TurnError | undefined;
  stepLabel: string | undefined;
  destination: Destination | null;
  /** The latest reply that used the private wallet shows its live state. */
  walletCard?: boolean;
}

// The reference's msgNode/fillA for an assistant reply: logo, thinking line, tool steps, text, stop note, actions.
function AssistantMessage({ message, previous, isLatest, turnError, stepLabel, destination, walletCard }: AssistantProps) {
  const [recordOpen, setRecordOpen] = useState(false);
  const [folded, setFolded] = useState(message.status !== "streaming");
  const [traced, setTraced] = useState<ToolStep[] | null>(null);
  const autoFolded = useRef(false);
  const streaming = message.status === "streaming";
  const steps = useToolSteps(stepLabel, message.status);
  const lazy = steps.length === 0 && message.status !== "streaming" && message.turnId !== "";
  const shown = steps.length > 0 ? steps : traced ?? [];
  const running = steps.some((s) => s.state === "run");
  const thinking = streaming && message.text === "" && steps.length === 0;
  const failure = failureOf(message, turnError, destination);
  const finished = !streaming && message.text.trim().length > 0;
  const typed = previous?.role === "user" && previous.turnId === message.turnId ? previous.text : null;
  const retryFrom = previous?.role === "user" ? previous.text : null;
  const retryText = isLatest && retryFrom ? retryFrom : null;

  // A finished turn reads its trace the first time its steps open, never on render.
  function toggleSteps(): void {
    if (folded && lazy && traced === null) {
      desktopAPI.getTurnTrace({ turnId: message.turnId }).then((r) => setTraced(stepsFromTrace(r)), () => setTraced([]));
    }
    setFolded(!folded);
  }

  useEffect(() => {
    if (!autoFolded.current && steps.length > 0 && !running && message.text !== "") {
      autoFolded.current = true;
      setFolded(true);
    }
  }, [steps.length, running, message.text]);

  return (
    <div class={`m-a${thinking || running ? " busy" : ""}`} data-mid={message.id} aria-busy={streaming ? "true" : undefined}>
      <span class="av"><LogoMark /></span>
      <div class="bd">
        <div class="think" hidden={!thinking}>
          <span class="shim">Thinking</span>
        </div>
        <div class="stepsSlot">
          <ToolSteps steps={shown} folded={folded} lazy={lazy} loaded={!lazy || traced !== null} onToggle={() => toggleSteps()} />
        </div>
        <div class="txt">{message.text.length > 0 && <Markdown text={message.text} streaming={streaming} />}</div>
        {!streaming && (message.paymentOffers?.length ?? 0) > 0 && (
          <div class="msg-payment-offers">
            {message.paymentOffers!.map((offer) => {
              const amountLabel = offer.unit === "USD" && offer.asset === "ETH"
                ? `$${offer.amount} USD in ${offer.asset}`
                : `${offer.amount} ${offer.asset}`;
              const recipientHeading = offer.recipientLabel
                ? `${offer.recipientLabel} (${offer.recipientAddress})`
                : offer.recipientAddress;
              const conflictWarnings = (offer.warnings ?? []).filter((w) => w !== "external_recipient");
              return (
                <div class={`msg-offer-card${offer.status !== "pending" ? " closed" : ""}`} key={offer.id}>
                  <div class="msg-offer-head">
                    <span class="msg-offer-amount">{amountLabel}</span>
                    <span class="msg-offer-chain">{offer.chainName}</span>
                  </div>
                  <div class="msg-offer-row">
                    <span class="msg-offer-k">To</span>
                    <code class="msg-pay-external-address">{recipientHeading}</code>
                  </div>
                  <div class="msg-offer-meta">
                    <span>Recipient: {offer.recipientSource}</span>
                    {offer.amountSource && offer.amountSource !== offer.recipientSource && (
                      <span> · Amount: {offer.amountSource}</span>
                    )}
                    {offer.expr && <span> · Calculated: {offer.expr}</span>}
                  </div>
                  {offer.recipientExternal && (
                    <div class="msg-offer-warn">
                      <IconWarning size={12} /> Not a saved contact. Native confirmation required before simulation.
                    </div>
                  )}
                  {conflictWarnings.map((w, idx) => (
                    <div class="msg-offer-warn" key={idx}>
                      <IconWarning size={12} /> {w}
                    </div>
                  ))}
                  {offer.status === "pending" ? (
                    <div class="msg-offer-actions">
                      <Button size="sm" onClick={() => void confirmPaymentOffer(message.conversationId, offer.id)}>
                        Review &amp; Prepare Payment
                      </Button>
                      <Button size="sm" variant="quiet" onClick={() => void dismissPaymentOffer(message.conversationId, offer.id)}>
                        Dismiss
                      </Button>
                    </div>
                  ) : (
                    <div class="msg-offer-status">
                      {offer.status === "confirmed" ? "Confirmed: payment review prepared." : "Dismissed."}
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}
        {!streaming && isLatest && (() => {
          const offeredHandles = new Set((message.paymentOffers ?? []).map((o) => o.recipientHandle));
          const unoffered = (message.externalAddresses ?? []).filter((a) => !offeredHandles.has(a.handle));
          if (unoffered.length === 0) return null;
          return (
            <div class="msg-pay-external">
              {unoffered.map((address) => (
                <div class="msg-pay-external-row" key={address.handle}>
                  <code class="msg-pay-external-address">{address.address}</code>
                  <span class="msg-meta">Not verified: it came from outside this app.</span>
                  <Button size="sm" onClick={() => void payExternalAddress(message.conversationId, address.handle)}>Pay this address</Button>
                </div>
              ))}
            </div>
          );
        })()}
        {turnError?.historyWriteFailed && (
          <p class="msg-meta msg-unsaved">
            <IconWarning size={12} /> Shown but not saved. This reply will be missing when you reopen the conversation.
          </p>
        )}
        {message.status === "stopped" && (
          <div class="stopped">Stopped{message.text.length === 0 ? " before any text arrived." : "."}</div>
        )}
        {failure && <Failure message={message} copy={failure} retryText={retryText} />}
        <div class="cardSlot">{!streaming && walletCard && <RailgunSyncCard sinceMs={previous?.createdAtMs ?? message.createdAtMs} />}</div>
        <div class="actSlot">{finished && <MessageActions message={message} retryText={retryText} />}</div>
        {!streaming && message.turnId && (
          <div class="msg-record">
            <RecordButton open={recordOpen} onToggle={() => setRecordOpen((open) => !open)} />
            {recordOpen && <ActionRecordView scope={message.turnId} typed={typed ?? undefined} />}
          </div>
        )}
      </div>
    </div>
  );
}

export interface MessageProps extends AssistantProps {}

// One message of the chat: a system line, a user bubble or an assistant reply.
export function Message(props: MessageProps) {
  const { message, previous } = props;
  if (message.role === "system") {
    return (
      <div class="msg msg-system">
        <p class="field-help">{message.text}</p>
      </div>
    );
  }
  if (message.role === "user") return <UserMessage message={message} />;
  if (message.text === "" && message.status === "complete" && previous?.role === "system") return null;
  return <AssistantMessage {...props} />;
}
