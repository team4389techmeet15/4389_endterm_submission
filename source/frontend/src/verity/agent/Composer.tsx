import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import type { ConversationView } from "../../bridge/api";
import type { Destination } from "../../lib/format";
import { useStore } from "../../lib/store";
import {
  activeConversationId,
  attachDocument,
  clearComposerRestore,
  newConversation,
  openSettings,
  sendMessage,
  setTheme,
  stopGeneration,
  store,
  toast,
} from "../../state/app";
import { Button } from "../../ui/controls";
import { IconError } from "../../ui/icons";
import { ClearerCopyNotice, DocumentChip } from "../../views/DocumentViews";
import { RecipientChip } from "./RecipientChip";
import { viewTransition } from "../motion";
import { DestinationBadge } from "./DestinationBadge";
import { ModelButton } from "./ModelPopover";
import { ShortcutCardButton } from "./ShortcutCardButton";
import { fillTemplate, hasPlaceholder } from "./prompts";
import { useSlash, type SlashActions } from "./SlashMenu";
import { PLACEHOLDER, useComposerGlow } from "./useComposerGlow";
import { useVoice } from "./useVoice";
import { useMobileLayout } from "../useMobileLayout";

const MAX_HEIGHT = 220;
const MAX_PENDING_DOCS = 5;

function joinWords(base: string, added: string): string {
  return base ? `${base} ${added}` : added;
}

// The send button's two states: the arrow, and the square that stops a running reply (.st1 and .st2 in the reference).
function SendButton({ disabled, stop, onClick }: { disabled: boolean; stop: boolean; onClick: () => void }) {
  return (
    <button type="button" class="send" id="send" disabled={disabled} aria-label={stop ? "Stop" : "Send"} onClick={onClick}>
      <svg class="i st1" viewBox="0 0 16 16" style={{ strokeWidth: 1.8 }} aria-hidden="true"><path d="M8 13V3M3.5 7.5 8 3l4.5 4.5" /></svg>
      <svg class="st2" width="12" height="12" viewBox="0 0 12 12" aria-hidden="true"><rect x="1" y="1" width="10" height="10" rx="2" fill="currentColor" /></svg>
    </button>
  );
}

function ComposerError({ conversationId }: { conversationId: string }) {
  const error = useStore(store, (s) => (s.composerError?.conversationId === conversationId ? s.composerError : null));
  if (!error) return null;
  const copy = error.copy;
  return (
    <div class="composer-error" role="alert">
      <IconError size={14} />
      <p>
        <strong>{copy.title}</strong>
        {copy.detail ? ` ${copy.detail}` : ""}
      </p>
      {copy.action === "settings" && <Button size="sm" variant="quiet" onClick={() => openSettings(copy.section)}>Open Settings</Button>}
      {copy.action === "new-chat" && <Button size="sm" variant="quiet" onClick={() => void newConversation()}>New chat</Button>}
    </div>
  );
}

// Notes under the box that Go's settings and the destination require (spec 5.3).
function ComposerNotes({ text, destination, voiceMeta }: { text: string; destination: Destination | null; voiceMeta: string | null }) {
  const guard = useStore(store, (s) => s.settings && !s.settings.inputGuardInstalled);
  return (
    <>
      {hasPlaceholder(text) && (
        <p class="composer-note" role="status">Replace the bracketed fields before sending. Use the menu’s Help command for supported assets and examples.</p>
      )}
      {voiceMeta !== null && text.trim() && (
        <p class="composer-note voice-note" role="note">From voice{voiceMeta ? ` (${voiceMeta})` : ""}. Check it before sending.</p>
      )}
      {guard && (
        <p class="composer-note composer-note-guard" role="note">Development build: messages are not yet screened for keys or seed phrases. Use made-up text only.</p>
      )}
      {destination?.remoteStreaming && (
        <p class="composer-note">
          Showing replies as they are written is on for this hosted endpoint, so packet sizes and timing can reveal information about replies to network observers.
        </p>
      )}
    </>
  );
}

function PendingDocuments({ conversationId, sending }: { conversationId: string; sending: boolean }) {
  const docs = useStore(store, (s) => s.documents[conversationId]);
  const pending = (docs ?? []).filter((d) => !d.turnId);
  return (
    <>
      {pending.length > 0 && (
        <div class="doc-chips doc-chips-pending" aria-label="Attached documents">
          {pending.map((d) => <DocumentChip key={d.id} doc={d} removable={!sending} />)}
        </div>
      )}
      {pending.map((d) => <ClearerCopyNotice key={`clearer-${d.id}`} doc={d} />)}
    </>
  );
}

// The reference's composer (#comp): the text box with its ring and glow, the chips bar, the slash menu, voice and send.
export function Composer({ conv, destination }: { conv: ConversationView | undefined; destination: Destination | null }) {
  const mobile = useMobileLayout();
  const key = conv?.id ?? "";
  const sending = useStore(store, (s) => !!s.sending[key]);
  const compacting = useStore(store, (s) => !!s.compacting[key]);
  const attaching = useStore(store, (s) => !!s.attaching[key]);
  const pendingCount = useStore(store, (s) => (s.documents[key] ?? []).filter((d) => !d.turnId).length);
  const [openingAttachment, setOpeningAttachment] = useState(false);
  const asking = useStore(store, (s) => (s.questions[key] ?? []).some((q) => q.status === "open"));
  const restore = useStore(store, (s) => (s.composerRestore?.conversationId === key ? s.composerRestore : null));
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const [focused, setFocused] = useState(false);
  const [caret, setCaret] = useState(0);
  const [voiceMeta, setVoiceMeta] = useState<string | null>(null);
  const [anchor, setAnchor] = useState<HTMLElement | null>(null);
  const comp = useRef<HTMLDivElement>(null);
  const ta = useRef<HTMLTextAreaElement>(null);
  const gt = useRef<HTMLSpanElement>(null);
  const pendingCaret = useRef<number | null>(null);
  const voiceBase = useRef<string | null>(null);
  // pastedRef holds, per conversation, what the user pasted or dropped into the composer since
  // the last send. Go treats what only pasted text gives as outside data (paste provenance).
  const pastedRef = useRef<Record<string, string[]>>({});
  // A running follow-up turn leaves the box free: a sent message stops it in Go.
  const streaming = !!conv?.activeTurn && !conv.followingUp;
  const text = drafts[key] ?? "";
  const textRef = useRef(text);
  textRef.current = text;

  const setDraft = (id: string, value: string) => setDrafts((d) => ({ ...d, [id]: value }));

  function setText(next: string, at = next.length): void {
    setDraft(key, next);
    setCaret(at);
    pendingCaret.current = at;
  }

  const voice = useVoice({
    comp,
    disabled: sending || streaming,
    onText: (heard, final) => {
      voiceBase.current ??= textRef.current;
      setDraft(key, joinWords(voiceBase.current, heard));
      if (!final) return;
      voiceBase.current = null;
      setVoiceMeta(final.changes.map((c) => `“${c.from}” → ${c.to}`).join(", "));
      ta.current?.focus();
    },
    onCancel: () => {
      if (voiceBase.current === null) return;
      setDraft(key, voiceBase.current);
      voiceBase.current = null;
    },
  });
  const glow = useComposerGlow({
    comp,
    gt,
    base: asking ? "Type your answer" : PLACEHOLDER,
    voiceText: voice.placeholder,
    idle: !text && !voice.listening && !streaming,
  });

  useEffect(() => setAnchor(comp.current), []);

  useEffect(() => {
    if (!restore) return;
    const { text: next, onlyIf } = restore;
    setDrafts((d) => (onlyIf !== undefined && (d[key] ?? "").trim() !== onlyIf.trim() ? d : { ...d, [key]: next }));
    clearComposerRestore(restore.nonce);
  }, [restore?.nonce]);

  useLayoutEffect(() => {
    const el = ta.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = `${Math.min(MAX_HEIGHT, el.scrollHeight)}px`;
    if (pendingCaret.current !== null) {
      el.focus();
      el.setSelectionRange(pendingCaret.current, pendingCaret.current);
      pendingCaret.current = null;
    }
  }, [text, key]);

  // recordPaste keeps text the user pasted or dropped into the composer, with the line ends
  // the text field gives it.
  function recordPaste(raw: string): void {
    const pastedText = raw.replace(/\r\n?/g, "\n");
    if (pastedText.trim() !== "") {
      pastedRef.current[key] = [...(pastedRef.current[key] ?? []), pastedText].slice(-16);
    }
  }

  // A chat that does not exist yet is created when the first message, or an attachment, needs it.
  async function ensureConversation(): Promise<string | null> {
    if (conv) return conv.id;
    await newConversation();
    return activeConversationId();
  }

  async function deliver(sent: string, fromOverride = false): Promise<void> {
    const pastes = fromOverride ? [] : (pastedRef.current[key] ?? []);
    // A paste still in the text is sent whole. Of one the user edited, each intact line
    // (at least 3 chars), each token of at least 8 chars, and each amount+unit span
    // (e.g. "50 USDC", "$120") that the text still holds is sent, so a pasted address or
    // amount in a trimmed paste stays pasted. Go reads the first 64 entries.
    const pasted = pastes
      .flatMap((p) => {
        if (sent.includes(p.trim())) return [p];
        const lines = p.split("\n").map((l) => l.trim()).filter((l) => l.length >= 3);
        const tokens = p.split(/\s+/).filter((t) => t.length >= 8);
        const amounts = [
          ...(p.match(/\b\d+(?:[.,]\d+)?\s*[A-Za-z]{2,10}\b/g) ?? []),
          ...(p.match(/[$€£¥₹]\s*\d+(?:[.,]\d+)?/g) ?? []),
        ].map((a) => a.trim());
        return [...new Set([...lines, ...tokens, ...amounts])].filter((piece) => sent.includes(piece));
      })
      .slice(0, 64);
    pastedRef.current[key] = [];
    const id = await ensureConversation();
    if (!id) {
      pastedRef.current[key] = [...pastes, ...(pastedRef.current[key] ?? [])];
      return;
    }
    pastedRef.current[id] = [];
    setDraft(key, "");
    setDraft(id, "");
    setVoiceMeta(null);
    if (!(await sendMessage(id, sent, pasted))) {
      setDrafts((d) => ({ ...d, [id]: d[id] ? d[id] ?? "" : sent }));
      pastedRef.current[id] = [...pastes, ...(pastedRef.current[id] ?? [])];
    }
  }

  function submit(override?: string): void {
    const sent = (override ?? text).trim();
    if ((!sent && pendingCount === 0) || sending || streaming || hasPlaceholder(sent)) return;
    void deliver(sent, override !== undefined);
  }

  // Puts a command template in the box, fills what the app already knows, and selects the first field left to type.
  function prefill(template: string): void {
    setText(template);
    void fillTemplate(template).then((filled) => {
      setDrafts((d) => (d[key] === template ? { ...d, [key]: filled } : d));
      window.setTimeout(() => {
        const el = ta.current;
        const m = /\[[^\]]+\]/.exec(el?.value ?? "");
        if (el && m) el.setSelectionRange(m.index, m.index + m[0].length);
      }, 0);
    });
  }

  // Attach keeps the old guards: not while sending, streaming or attaching, and at most five pending documents.
  async function attach(): Promise<void> {
    const s = store.get();
    const pending = (s.documents[key] ?? []).filter((d) => !d.turnId).length;
    if (sending || streaming || openingAttachment || s.attaching[key]) return;
    if (pending >= MAX_PENDING_DOCS) return toast("Up to 5 documents can be attached to one message.");
    setOpeningAttachment(true);
    try {
      const draft = textRef.current;
      const id = await ensureConversation();
      if (!id) return;
      if (!conv) setDraft(id, draft);
      await attachDocument(id);
    } finally {
      setOpeningAttachment(false);
      ta.current?.focus();
    }
  }

  const actions: SlashActions = {
    setText,
    prefill,
    submit,
    attach: () => void attach(),
    newChat: () => void newConversation(),
    toggleTheme: () => viewTransition(() => setTheme(store.get().ui.theme === "dark" ? "light" : "dark")),
  };
  const slash = useSlash({ text, caret, anchor, actions });

  function onKeyDown(e: KeyboardEvent): void {
    if (slash.onKey(e)) return;
    if (e.key === "Tab" && !e.shiftKey && !text && glow.tip) {
      e.preventDefault();
      setText(glow.placeholder);
      return;
    }
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      if (!streaming) submit();
    }
  }

  function onPointerDown(e: PointerEvent): void {
    const target = e.target as Element;
    if (!target.closest("button") && target !== ta.current) {
      e.preventDefault();
      ta.current?.focus();
    }
  }

  const cls = `comp${focused ? " focus" : ""}${text ? " typed" : ""}${voice.listening ? " voice" : ""}${streaming ? " streaming" : ""}${glow.tip ? " has-tip" : ""}`;
  const canSend = (text.trim().length > 0 || pendingCount > 0) && !sending && !hasPlaceholder(text);
  return (
    <>
      <ComposerError conversationId={key} />
      <div class="tray" id="tray" aria-live="polite" />
      {conv && <PendingDocuments conversationId={conv.id} sending={sending} />}
      <div class={cls} id="comp" ref={comp} onPointerDown={onPointerDown}>
        <span class="cbase" />
        <span class="cring" />
        <span class="cglow" />
        <div class="phx">
          <span class="gl" data-t={glow.placeholder}>
            <span class="gt" data-t={glow.placeholder} ref={gt} onAnimationEnd={glow.onGlowEnd}>{glow.placeholder}</span>
          </span>
        </div>
        <textarea
          id="ta"
          ref={ta}
          rows={1}
          enterkeyhint="send"
          value={text}
          placeholder={glow.placeholder}
          aria-label="Message"
          aria-describedby="composer-destination"
          onInput={(e) => {
            const el = e.currentTarget as HTMLTextAreaElement;
            setDraft(key, el.value);
            if (el.value.trim() === "") pastedRef.current[key] = [];
            setCaret(el.selectionEnd ?? el.value.length);
          }}
          onPaste={(e) => recordPaste(e.clipboardData?.getData("text/plain") ?? "")}
          onDrop={(e) => recordPaste(e.dataTransfer?.getData("text/plain") ?? "")}
          onClick={(e) => {
            setCaret((e.currentTarget as HTMLTextAreaElement).selectionEnd ?? 0);
            slash.reopen();
          }}
          onFocus={() => {
            setFocused(true);
            if (!text && !voice.listening) glow.glow();
          }}
          onBlur={() => setFocused(false)}
          onKeyDown={onKeyDown}
        />
        <div class="cbar">
          <button type="button" class="cb icon" id="attachDocumentBtn" title={pendingCount >= MAX_PENDING_DOCS ? "Up to 5 documents per message" : "Attach a PDF, image, or text file"} aria-label="Attach document" aria-busy={openingAttachment || attaching} disabled={sending || streaming || openingAttachment || attaching || pendingCount >= MAX_PENDING_DOCS} onClick={() => void attach()}>
            <svg class="i" viewBox="0 0 16 16" style={{ width: "16px", height: "16px", strokeWidth: 1.5 }} aria-hidden="true"><path d="m5.5 8.5 4.8-4.8a2.1 2.1 0 0 1 3 3l-6.1 6.1a3.2 3.2 0 0 1-4.5-4.5l6-6M4.8 10.7l5.9-5.9" /></svg>
          </button>
          <button type="button" class="cb icon" id="attachBtn" title="Commands" aria-label="Commands" onClick={() => { setText("/", 1); slash.reopen(); }}>
            <svg class="i" viewBox="0 0 16 16" style={{ width: "16px", height: "16px", strokeWidth: 1.5 }} aria-hidden="true"><path d="M10.5 2.5 5.5 13.5" /></svg>
          </button>
          <RecipientChip text={text} onChange={setText} />
          <DestinationBadge destination={destination} />
          <span class="gr" />
          {!mobile && <ModelButton conv={conv} />}
          <ShortcutCardButton disabled={sending || streaming} />
          <button type="button" class="cb icon mic" id="micBtn" title={voice.title} aria-label={voice.listening ? "Stop voice input" : "Start voice input"} aria-pressed={voice.listening} disabled={voice.busy || (!voice.listening && (sending || streaming))} onClick={voice.toggle}>
            <svg class="i" viewBox="0 0 16 16" aria-hidden="true">
              <rect x="5.5" y="1.5" width="5" height="8.5" rx="2.5" />
              <path d="M3 7.5a5 5 0 0 0 10 0M8 12.5V15" />
            </svg>
          </button>
          <SendButton stop={streaming} disabled={!streaming && !canSend} onClick={() => (streaming && conv ? void stopGeneration(conv.id) : submit())} />
        </div>
      </div>
      {slash.menu}
      {sending && compacting && <p class="composer-note" role="status">Compacting earlier messages</p>}
      <ComposerNotes text={text} destination={destination} voiceMeta={voiceMeta} />
    </>
  );
}
