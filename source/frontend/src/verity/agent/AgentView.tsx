import { Fragment } from "preact";
import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import type { ConversationView } from "../../bridge/api";
import { placeEvents } from "../../lib/events";
import { conversationDestination, describeConnection, type Destination } from "../../lib/format";
import { useStore } from "../../lib/store";
import { isEmptyChat, loadConversation, newConversation, setPickerOpen, store } from "../../state/app";
import { Button, Skeleton } from "../../ui/controls";
import { Banner, EmptyState, Kbd } from "../../ui/feedback";
import { modKey } from "../../lib/keys";
import { IconChat, IconCompose } from "../../ui/icons";
import { DocumentPanel } from "../../views/DocumentViews";
import { ContactChoice } from "../../views/ContactChoice";
import { QuestionCard } from "../../views/QuestionCard";
import { openSettings } from "../../state/app";
import { reducedMotion } from "../motion";
import { EventNote } from "./ChatEvents";
import { Composer } from "./Composer";
import { Message } from "./Message";

import { activities, paymentActivity } from "../paymentState";
import { DraftMini, PaymentMini, PaymentTray } from "../PaymentActivity";
import { Logo } from "../icons";

const NEAR_BOTTOM = 140;
const DOCK_MOVE_MS = 560;

// The reference's greet().
function greet(): string {
  const h = new Date().getHours();
  return h < 5 ? "Working late" : h < 12 ? "Good morning" : h < 17 ? "Good afternoon" : "Good evening";
}

// Shows the reference greeting before the first message.
function Hero({ conv, destination }: { conv: ConversationView | undefined; destination: Destination | null }) {
  return (
    <div class="hero">
      <div class="mobile-hero-logo" aria-hidden="true"><Logo /></div>
      <h2><span>{greet()}, <span class="gname">there</span></span></h2>
      {conv?.readOnly ? <p>This conversation has no messages.</p> : !destination && <p>Set up a model to start chatting.</p>}
    </div>
  );
}

// The message log is aria-live="off"; this region speaks once when a reply finishes, stops or fails.
function TurnAnnouncer() {
  const a = useStore(store, (s) => s.turnAnnouncement);
  return (
    <div class="visually-hidden" role="status" aria-live="polite">
      <p key={a.seq}>{a.text}</p>
    </div>
  );
}

function Loading() {
  return (
    <div class="msgs" aria-busy="true" aria-label="Loading messages">
      <div class="m-u"><Skeleton width="medium" /></div>
      <div class="m-a">
        <span class="av" />
        <div class="bd"><Skeleton lines={4} /></div>
      </div>
    </div>
  );
}

// The reference's #msgs: messages, with the questions, status lines and settlement lines that belong after them.
function Messages({ conv, destination, fresh }: { conv: ConversationView; destination: Destination | null; fresh: boolean }) {
  const messages = useStore(store, (s) => s.messages[conv.id]) ?? [];
  const turnErrors = useStore(store, (s) => s.turnErrors);
  const turnSteps = useStore(store, (s) => s.turnSteps);
  const settlements = useStore(store, (s) => s.settlements[conv.id]);
  const questions = useStore(store, (s) => s.questions[conv.id]);
  const events = useStore(store, (s) => s.events[conv.id]);
  const payments = useStore(paymentActivity, (s) => s.conversationId === conv.id ? s.payments : null);
  const tracked = activities(payments);
  // A call draft, such as closing a liquidity position, waits for review as a transfer does.
  const drafts = (payments?.proposals ?? []).filter((p) => (p.kind === "admit" && p.mode !== "explain") || (p.kind === "call" && !!p.call));
  const placed = placeEvents(messages, events ?? []);
  const walletCardId = messages.filter((m) => m.privateWallet).at(-1)?.id;
  return (
    <div class={`msgs${fresh ? " static" : ""}`} id="msgs" role="log" aria-label="Messages" aria-live="off">
      {placed.before.map((e) => <EventNote key={e.id} conv={conv} event={e} />)}
      {messages.map((m, i) => (
        <Fragment key={m.id}>
          <Message message={m} previous={messages[i - 1]} isLatest={i === messages.length - 1} turnError={turnErrors[m.id]} stepLabel={turnSteps[m.turnId]} destination={destination} walletCard={m.id === walletCardId} />
          {m.role === "assistant" &&
            (questions ?? []).filter((q) => q.turnId === m.turnId).map((q) => <QuestionCard key={q.id} conversationId={conv.id} question={q} readOnly={conv.readOnly} />)}
          {(placed.after.get(m.id) ?? []).map((e) => <EventNote key={e.id} conv={conv} event={e} />)}
        </Fragment>
      ))}
      {(settlements ?? [])
        .filter((line, index, lines) => !lines.slice(index + 1).some((later) => later.reviewId === line.reviewId))
        .filter((line) => !(events ?? []).some((e) => e.reviewId === line.reviewId))
        .map((line) => {
          const payment = tracked.find((p) => p.reviewId === line.reviewId) ?? { reviewId: line.reviewId, state: line.state, ...(line.txHash ? { txHash: line.txHash } : {}), ...(line.outcome ? { outcome: line.outcome } : {}), ...(line.replacedBy ? { replacedBy: line.replacedBy } : {}) };
          return <div class="m-a" key={line.reviewId + line.text}>
            <span class="av" />
            <div class="bd"><PaymentMini payment={payment} conversationId={conv.id} /></div>
          </div>;
        })}
      {tracked.filter((p) => !(events ?? []).some((e) => e.reviewId === p.reviewId) && !(settlements ?? []).some((line) => line.reviewId === p.reviewId)).map((payment) => <div class="payment-chat-card" key={payment.reviewId}><PaymentMini payment={payment} conversationId={conv.id} /></div>)}
      {drafts.length > 0 && <div class="payment-chat-card"><DraftMini drafts={drafts} conversationId={conv.id} /></div>}
    </div>
  );
}

function ReadOnlyBar({ conv }: { conv: ConversationView }) {
  const keychain = (conv.readOnlyReason ?? "").includes("Keychain");
  return (
    <Banner
      tone={keychain ? "warning" : "info"}
      title={keychain ? "Locked until Keychain is available" : "Read-only conversation"}
      actions={
        keychain ? (
          <Button size="sm" onClick={() => openSettings("security")}>Keychain status</Button>
        ) : (
          <Button size="sm" variant="primary" icon={<IconCompose />} onClick={() => void newConversation()}>New chat</Button>
        )
      }
    >
      {conv.readOnlyReason ?? "This conversation can no longer send messages."}
      {!keychain && conv.destinationLabel && <span class="readonly-dest"> It started with <span class="mono">{conv.destinationLabel}</span>.</span>}
    </Banner>
  );
}

// Keeps the log at the bottom while the reader is near it, as the reference's nearBottom and toBottom do.
function useStickToBottom(scroller: { current: HTMLDivElement | null }, content: { current: HTMLDivElement | null }, key: string | null, count: number): void {
  const stick = useRef(true);
  const lastCount = useRef(count);

  useLayoutEffect(() => {
    stick.current = true;
    const el = scroller.current;
    const body = content.current;
    if (!el || !body) return;
    const toBottom = () => stick.current && (el.scrollTop = el.scrollHeight);
    const onScroll = () => {
      stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < NEAR_BOTTOM;
    };
    el.addEventListener("scroll", onScroll);
    const observer = new ResizeObserver(toBottom);
    observer.observe(body);
    return () => {
      el.removeEventListener("scroll", onScroll);
      observer.disconnect();
    };
  }, [key]);

  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && stick.current) el.scrollTo({ top: el.scrollHeight, behavior: lastCount.current > 0 && count - lastCount.current > 0 && count - lastCount.current <= 2 && !reducedMotion() ? "smooth" : "auto" });
    lastCount.current = count;
  });
}

// The dock rises or settles when the chat leaves or enters the empty state, as the reference's renderChat animates it.
function useDockMove(dock: { current: HTMLDivElement | null }, empty: boolean): void {
  const was = useRef(empty);
  const top = useRef<number | null>(null);
  useLayoutEffect(() => {
    const el = dock.current;
    if (!el) return;
    const now = el.getBoundingClientRect().top;
    if (was.current !== empty && top.current !== null && el.animate && !reducedMotion()) {
      const dy = top.current - now;
      if (Math.abs(dy) > 4) el.animate([{ transform: `translateY(${dy}px)` }, { transform: "none" }], { duration: DOCK_MOVE_MS, easing: "cubic-bezier(.22,1,.36,1)" });
    }
    was.current = empty;
    top.current = now;
  });
}

// The Agent view of the reference: #chatScroll with the hero or the messages, and the #dock with the composer.
export function AgentView({ conversationId }: { conversationId: string | null }) {
  const conv = useStore(store, (s) => (conversationId ? s.conversations.find((c) => c.id === conversationId) : undefined));
  const settings = useStore(store, (s) => s.settings);
  const empty = useStore(store, (s) => isEmptyChat(s, conversationId));
  const messages = useStore(store, (s) => (conversationId ? s.messages[conversationId] : undefined));
  const loading = useStore(store, (s) => !!conv && s.loadingConversation === conv.id);
  const loadError = useStore(store, (s) => (conv ? s.conversationError[conv.id] : undefined));
  const scroller = useRef<HTMLDivElement>(null);
  const col = useRef<HTMLDivElement>(null);
  const dock = useRef<HTMLDivElement>(null);
  const [fresh, setFresh] = useState(true);
  const pickerAsked = useStore(store, (s) => s.pickerOpen);
  const defaultModel = settings?.models.find((m) => m.id === settings.defaultModelId);
  // A chat that is not open yet will use the default model, so its destination is that one.
  const destination = conv ? conversationDestination(settings, conv) : defaultModel ? describeConnection(settings, defaultModel) : null;
  const missing = !!conversationId && !conv;

  useStickToBottom(scroller, col, conv?.id ?? null, messages?.length ?? 0);
  useDockMove(dock, empty);
  useLayoutEffect(() => setFresh(true), [conv?.id]);
  useEffect(() => {
    if (pickerAsked && conv?.readOnly) setPickerOpen(false);
  }, [pickerAsked, conv?.readOnly]);
  useEffect(() => {
    if (!fresh) return;
    const frame = requestAnimationFrame(() => setFresh(false));
    return () => cancelAnimationFrame(frame);
  }, [fresh, conv?.id]);

  let body;
  if (missing) {
    body = (
      <EmptyState icon={<IconChat size={28} />} title="No conversation selected" actions={<Button variant="primary" icon={<IconCompose />} onClick={() => void newConversation()}>New chat</Button>}>
        <p>Start a new chat with <Kbd>{modKey}N</Kbd>.</p>
      </EmptyState>
    );
  } else if (empty) body = <Hero conv={conv} destination={destination} />;
  else if (loadError && conv) {
    body = (
      <Banner tone="error" title="This conversation could not be loaded." actions={<Button size="sm" onClick={() => void loadConversation(conv.id)}>Try again</Button>}>
        {loadError.title}
      </Banner>
    );
  } else if (!conv || loading || !messages) body = <Loading />;
  else body = <Messages conv={conv} destination={destination} fresh={fresh} />;

  return (
    <>
      <div class="scroller" id="chatScroll" ref={scroller}>
        <div class="chatcol" id="chatCol" ref={col}>
          {body}
          {conv && !conv.readOnly && <ContactChoice conversationId={conv.id} />}
        </div>
      </div>
      <div class="dock" id="dock" ref={dock}>
        <div class="dock-in">
          {conv && !conv.readOnly && <PaymentTray key={conv.id} conversationId={conv.id} />}
          {conv?.readOnly ? <ReadOnlyBar conv={conv} /> : <Composer conv={conv} destination={destination} />}
        </div>
      </div>
      <TurnAnnouncer />
      <DocumentPanel />
    </>
  );
}
