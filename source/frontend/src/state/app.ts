import {
  desktopAPI,
  subscribeAppNotices,
  subscribeNotices,
  type CallStatusNotice,
  type ChatDoneNotice,
  type ContactChoiceView,
  type ConversationView,
  type EventView,
  type LabelChoice,
  type LeftoverAllowance,
  type DocumentDetail,
  type DocumentView,
  type MessageView,
  type IncomingPayment,
  type PaymentTrackingNotice,
  type QuestionView,
  type SequencePausedNotice,
  type SequenceStoppedNotice,
  type SettingsSection,
  type SettingsView,
  type UIPreferences,
  type UIView,
  type WalletResultNotice,
  type WalletStateView,
} from "../bridge/api";
import { createStore } from "../lib/store";
import { capFirst, describeError, describeThrown, errorCode, type ErrorCopy } from "../lib/errors";
import { newRequestId, titleFromMessage } from "../lib/format";
import { getEffort } from "./effort";

export type OverviewTab = "portfolio" | "trading" | "gmx" | "lending" | "morpho" | "staking" | "flash" | "lp" | "bridge";

export type Route =
  | { view: "connect" }
  | { view: "setup" }
  | { view: "agent"; conversationId: string | null }
  | { view: "overview"; tab?: OverviewTab }
  | { view: "approvals" }
  | { view: "contacts" }
  | { view: "wallet" }
  | { view: "help" }
  | { view: "settings"; section?: SettingsSection };

const DEFAULT_UI: UIPreferences = { theme: "dark", lastView: "agent" };
const UI_VIEWS: ReadonlySet<string> = new Set<UIView>(["agent", "overview", "approvals", "contacts", "wallet", "settings"]);

export interface Toast {
  id: number;
  text: string;
  tone: "neutral" | "error";
  // An action toast stays up longer and offers one button, such as "Fill now".
  // onExpire runs when the toast goes away without its action, for example to commit a delete that offered Undo.
  action?: { label: string; run: () => void; onExpire?: () => void };
  // Set while the toast plays the reference's exit motion.
  leaving?: boolean;
  // Set by See more: the full text shows and the toast stays until dismissed.
  expanded?: boolean;
}

// The reference's toast timings: 2.6 s, 5.2 s with an action, removal 260 ms after the exit motion starts, at most 3.
// Error toasts carry safety content (spec 5.3), so they stay as long as action toasts.
const TOAST_MS = 2600;
const TOAST_LONG_MS = 5200;
const TOAST_EXIT_MS = 260;
const TOAST_MAX = 3;

export interface LeftoverEntry extends LeftoverAllowance {
  sequenceId: string;
  revokePending?: boolean;
  // The call action of the revoke that the user started for this allowance.
  revokeActionId?: string;
}

export interface PausedEntry extends SequencePausedNotice {
  revokePending?: boolean;
  revokeActionId?: string;
}

export interface TurnError {
  code: string;
  message: string;
  historyWriteFailed?: boolean;
}

// One payment outcome shown in the chat that proposed the payment. Lines live only in memory.
export interface SettlementLine {
  reviewId: string;
  state: string;
  outcome?: string;
  replacedBy?: string;
  text: string;
  txHash?: string;
}

// A payment that ended without a receipt, so it leaves Go's list of active payments. The
// Payment activity list keeps it for this session.
export interface EndedPayment {
  reviewId: string;
  state: "dropped" | "cancelled";
  txHash?: string;
}

export interface ComposerError {
  conversationId: string;
  copy: ErrorCopy;
}

// A contact choice Go asked for before starting a turn: the text to send again, its request
// ID, the question, and the answers already given for that text.
export interface PendingContactChoice {
  text: string;
  requestId: string;
  choice: ContactChoiceView;
  choices: LabelChoice[];
  pasted: string[];
}

export interface AppState {
  boot: "loading" | "ready" | "failed";
  bootError: ErrorCopy | null;
  bootCode: string;
  route: Route;
  // Set while the connect card plays its exit over the app that just opened.
  authLeaving: boolean;
  ui: UIPreferences;
  settings: SettingsView | null;
  conversations: ConversationView[];
  messages: Record<string, MessageView[]>;
  loadingConversation: string | null;
  conversationError: Record<string, ErrorCopy>;
  turnErrors: Record<number, TurnError>;
  // Latest chat.step label per running turn, keyed by turnId.
  turnSteps: Record<string, string>;
  // Payment outcome lines per conversation, from payment.status_updated and payment.receipt.
  settlements: Record<string, SettlementLine[]>;
  endedPayments: EndedPayment[];
  // Allowances that calls sent one at a time left open, from call.sequence_stopped. They
  // live in memory, like the shown-allowance list in Go.
  leftovers: LeftoverEntry[];
  // Calls sent one at a time whose next call waits for the user, from call.sequence_paused.
  pausedSequences: PausedEntry[];
  sending: Record<string, boolean>;
  // Conversations whose sent message waits for the compaction of earlier turns, from
  // chat.compacting.
  compacting: Record<string, boolean>;
  composerError: ComposerError | null;
  // Text to place back in the composer after a failed send or an "Edit and resend". With
  // onlyIf set, the composer takes it only while it still holds that text.
  composerRestore: { conversationId: string; text: string; nonce: number; onlyIf?: string } | null;
  shortcutReview: { conversationId: string; link: IncomingPayment; turnId: string | null; complete: boolean } | null;
  // Open contact choices, keyed by conversation ID.
  contactChoice: Record<string, PendingContactChoice>;
  // The model's questions per conversation, as Go stored them.
  questions: Record<string, QuestionView[]>;
  // The app events per conversation, as Go stored them: the chat's persistent status lines.
  events: Record<string, EventView[]>;
  wallet: WalletStateView | null;
  walletOutcome: WalletResultNotice | null;
  toasts: Toast[];
  // A triggered order the user chose to fill from a popup; TradingView prepares it.
  pendingFill: string | null;
  // Set while autopay holds the simulator paying due grant periods.
  autopay: { running: boolean; count: number };
  // The order that reached its price (trade.triggered). review is set when the user asks
  // to see its fill; the orders panel then prepares the review and clears this.
  readyOrder: { id: string; review: boolean } | null;
  pickerOpen: boolean;
  // Spoken by a polite live region when a reply in the open conversation ends.
  turnAnnouncement: { text: string; seq: number };
  // Attached documents per conversation, oldest first. A document without turnId is
  // waiting in the composer for the next message.
  documents: Record<string, DocumentView[]>;
  attaching: Record<string, boolean>;
  // The document whose readings are open in the reading panel.
  openDocument: DocumentDetail | null;
}

export const store = createStore<AppState>({
  boot: "loading",
  bootError: null,
  bootCode: "",
  route: { view: "agent", conversationId: null },
  authLeaving: false,
  ui: DEFAULT_UI,
  settings: null,
  conversations: [],
  messages: {},
  loadingConversation: null,
  conversationError: {},
  turnErrors: {},
  turnSteps: {},
  settlements: {},
  endedPayments: [],
  leftovers: [],
  pausedSequences: [],
  sending: {},
  compacting: {},
  composerError: null,
  composerRestore: null,
  shortcutReview: null,
  contactChoice: {},
  questions: {},
  events: {},
  wallet: null,
  walletOutcome: null,
  toasts: [],
  pendingFill: null,
  autopay: { running: false, count: 0 },
  readyOrder: null,
  pickerOpen: false,
  turnAnnouncement: { text: "", seq: 0 },
  documents: {},
  attaching: {},
  openDocument: null,
});

let toastSeq = 1;
let restoreSeq = 1;
const convLoadSeq = new Map<string, number>();

export function toast(text: string, tone: Toast["tone"] = "neutral", action?: Toast["action"]): void {
  const id = toastSeq++;
  const active = store.get().toasts.filter((t) => !t.leaving);
  const dropped = active.slice(0, Math.max(0, active.length - (TOAST_MAX - 1)));
  dropped.forEach((t) => t.action?.onExpire?.());
  const shown = capFirst(text);
  const next: Toast = action ? { id, text: shown, tone, action } : { id, text: shown, tone };
  store.set((s) => ({ toasts: [...s.toasts.filter((t) => !dropped.includes(t)), next] }));
  window.setTimeout(() => {
    if (!store.get().toasts.find((t) => t.id === id)?.expanded) dismissToast(id);
  }, action || tone === "error" ? TOAST_LONG_MS : TOAST_MS);
}

// Shows a toast's whole text and keeps it up until the user dismisses it.
export function expandToast(id: number): void {
  store.set((s) => ({ toasts: s.toasts.map((x) => (x.id === id ? { ...x, expanded: true } : x)) }));
}

// requestFill opens the Overview Trading tab, where TradingView prepares the order's fill and shows its
// review; the user approves there and signs in the browser wallet.
export function requestFill(orderId: string): void {
  store.set({ pendingFill: orderId });
  navigate({ view: "overview", tab: "trading" });
}

// Starts a toast's exit motion and removes it after; acted says whether its action ran.
export function dismissToast(id: number, acted = false): void {
  const t = store.get().toasts.find((x) => x.id === id);
  if (!t || t.leaving) {
    return;
  }
  if (!acted) {
    t.action?.onExpire?.();
  }
  store.set((s) => ({ toasts: s.toasts.map((x) => (x.id === id ? { ...x, leaving: true } : x)) }));
  window.setTimeout(() => store.set((s) => ({ toasts: s.toasts.filter((x) => x.id !== id) })), TOAST_EXIT_MS);
}

export function navigate(route: Route): void {
  releaseSection?.();
  store.set({ route, pickerOpen: false });
  if (UI_VIEWS.has(route.view)) {
    saveUI({ lastView: route.view as UIView });
  }
  if (route.view === "agent" && route.conversationId) {
    void loadConversation(route.conversationId);
  }
  if (route.view === "settings" && route.section) {
    scrollToSettingsSection(route.section);
  }
}

// Stores a change to the theme or the last view through the bridge; a failed write keeps the local value.
function saveUI(patch: Partial<UIPreferences>): void {
  const prev = store.get().ui;
  const next = { ...prev, ...patch };
  if (next.theme === prev.theme && next.lastView === prev.lastView) {
    return;
  }
  store.set({ ui: next });
  desktopAPI.setUIPreferences(next).catch(() => undefined);
}

// Shows a theme on the page and saves it.
export function setTheme(theme: UIPreferences["theme"]): void {
  document.documentElement.dataset.theme = theme;
  saveUI({ theme });
}

// The route a stored view opens: the agent opens the latest conversation, as before.
function routeFor(view: UIView, conversations: ConversationView[]): Route {
  return view === "agent" ? { view: "agent", conversationId: conversations[0]?.id ?? null } : { view };
}

// Every "Open Settings" control goes through here, so each one says which section it concerns.
export function openSettings(section?: SettingsSection): void {
  // The wallet browser lives on the Wallet page.
  if (section === "wallet") {
    navigate({ view: "wallet" });
    return;
  }
  navigate(section ? { view: "settings", section } : { view: "settings" });
}

const SECTION_SETTLE_MS = 3000;
const userScrollInput = ["wheel", "touchmove", "keydown", "pointerdown"] as const;
let releaseSection: (() => void) | null = null;

// The Settings view may only now be mounting, and a link inside it may point at the section it is
// already showing, so the scroll cannot hang on a route change. Wait for the render, then look up.
// The parts of the page then load on their own: one above the section pushes it down, and one below
// it gives it the room to reach the top. So the section is held at the top while the page settles,
// until the user scrolls or clicks.
function scrollToSettingsSection(section: SettingsSection): void {
  window.requestAnimationFrame(() => {
    releaseSection?.();
    const target = document.getElementById(`settings-${section}`);
    const body = target?.parentElement;
    if (!target || !body) {
      return;
    }
    const place = () => target.scrollIntoView({ block: "start" });
    place();
    const watcher = new ResizeObserver(place);
    watcher.observe(body);
    const timer = window.setTimeout(release, SECTION_SETTLE_MS);
    function release(): void {
      watcher.disconnect();
      window.clearTimeout(timer);
      for (const type of userScrollInput) {
        window.removeEventListener(type, release, true);
      }
      if (releaseSection === release) {
        releaseSection = null;
      }
    }
    for (const type of userScrollInput) {
      window.addEventListener(type, release, { capture: true, passive: true });
    }
    releaseSection = release;
  });
}

function sortConversations(list: ConversationView[]): ConversationView[] {
  return [...list].sort((a, b) => b.updatedAtMs - a.updatedAtMs);
}

function upsertConversation(conv: ConversationView): void {
  store.set((s) => {
    const rest = s.conversations.filter((c) => c.id !== conv.id);
    return { conversations: sortConversations([conv, ...rest]) };
  });
}

// The local database is gone for this session (for example, data saved by a newer version).
// Every view depends on it, so the whole window switches to a blocking state.
export function checkFatal(err: unknown): boolean {
  if (errorCode(err) !== "storage_unavailable") {
    return false;
  }
  store.set({ boot: "failed", bootError: describeThrown(err), bootCode: "storage_unavailable", pickerOpen: false });
  return true;
}

// --- Wallet gate ---

// The route the wallet gate returns to after the wallet reconnects.
let resumeRoute: Route | null = null;
let walletGateSkipped = false;

// The shell opens only while a browser wallet is connected (spec 5.9).
export function walletConnected(wallet: WalletStateView | null): boolean {
  return !!wallet?.connected && wallet.source === "bridge";
}

// After a connection: setup until a model exists, else the route the gate closed, else the stored view.
function routeAfterConnect(): Route {
  const s = store.get();
  if (!s.settings || s.settings.models.length === 0) {
    return { view: "setup" };
  }
  return resumeRoute ?? routeFor(s.ui.lastView, s.conversations);
}

// A wallet that is no longer connected closes the shell and remembers where the user was.
function applyWalletGate(wallet: WalletStateView): void {
  const s = store.get();
  if (walletConnected(wallet)) walletGateSkipped = false;
  if (s.boot !== "ready" || walletConnected(wallet) || walletGateSkipped || s.route.view === "connect") {
    return;
  }
  resumeRoute = s.route;
  store.set({ walletOutcome: null, authLeaving: false });
  navigate({ view: "connect" });
}

// Leaves the connect card once the wallet is connected, and returns the route it opened.
export function enterApp(): Route {
  const route = routeAfterConnect();
  resumeRoute = null;
  navigate(route);
  return route;
}

// Allows setup and chat without granting any wallet or payment authorization.
export function skipWalletConnection(): void {
  walletGateSkipped = true;
  const s = store.get();
  navigate(!s.settings?.models.length ? { view: "setup" } : { view: "agent", conversationId: s.conversations[0]?.id ?? null });
}

// Forgets the wallet and returns to the connect card; the extension keeps its own site permission.
export async function signOut(): Promise<void> {
  try {
    const res = await desktopAPI.forgetWallet();
    resumeRoute = null;
    walletGateSkipped = false;
    store.set({ walletOutcome: null, authLeaving: false });
    navigate({ view: "connect" });
    toast(res.extensionGuidance);
    await refreshWallet();
  } catch (err) {
    toast(describeThrown(err).title, "error");
  }
}

// --- Boot ---

export async function boot(): Promise<void> {
  store.set({ boot: "loading", bootError: null, bootCode: "" });
  try {
    const [settings, convs, wallet, ui] = await Promise.all([
      desktopAPI.getSettings(),
      desktopAPI.listConversations(),
      desktopAPI.getWalletState().catch(() => null),
      desktopAPI.getUIPreferences().catch(() => DEFAULT_UI),
    ]);
    const conversations = sortConversations(convs.conversations);
    document.documentElement.dataset.theme = ui.theme;
    resumeRoute = null;
    store.set({ settings, conversations, wallet, ui });
    const route: Route = walletConnected(wallet) ? routeAfterConnect() : { view: "connect" };
    store.set({ boot: "ready", route });
    startAlertCatchUp();
    if (route.view === "agent" && route.conversationId) {
      void loadConversation(route.conversationId);
    }
  } catch (err) {
    store.set({ boot: "failed", bootError: describeThrown(err), bootCode: errorCode(err) });
  }
}

export async function refreshSettings(): Promise<SettingsView | null> {
  try {
    const settings = await desktopAPI.getSettings();
    store.set({ settings });
    return settings;
  } catch (err) {
    if (!checkFatal(err)) {
      toast(describeThrown(err).title, "error");
    }
    return null;
  }
}

export async function refreshConversations(): Promise<void> {
  try {
    const res = await desktopAPI.listConversations();
    store.set({ conversations: sortConversations(res.conversations) });
  } catch {
    // The list keeps its last known state; the next action retries.
  }
}

export async function refreshWallet(): Promise<WalletStateView | null> {
  try {
    const wallet = await desktopAPI.getWalletState();
    store.set({ wallet });
    applyWalletGate(wallet);
    return wallet;
  } catch {
    return null;
  }
}

// --- Conversations ---

export function pendingDocuments(conversationId: string): DocumentView[] {
  return (store.get().documents[conversationId] ?? []).filter((d) => !d.turnId);
}

export async function loadDocuments(conversationId: string): Promise<void> {
  try {
    const res = await desktopAPI.listDocuments({ conversationId });
    store.set((s) => ({ documents: { ...s.documents, [conversationId]: res.documents } }));
  } catch {
    // A build without document support lists none.
  }
}

export async function attachDocument(conversationId: string): Promise<void> {
  if (store.get().attaching[conversationId]) {
    return;
  }
  if (pendingDocuments(conversationId).length >= 5) {
    toast("A message can send at most 5 documents.", "error");
    return;
  }
  // In a browser against the devserver there is no native file dialog: the browser's own
  // picker stands in for it. import.meta.env.DEV is false in builds, so this never ships.
  if (import.meta.env.DEV) {
    const dev = await import("../dev/httpBackend");
    if (dev.isHttpBackend() && !(await dev.pickDocumentForDevserver())) {
      return;
    }
  }
  store.set((s) => ({ attaching: { ...s.attaching, [conversationId]: true } }));
  try {
    const res = await desktopAPI.attachDocument({ conversationId });
    const doc = res.document;
    if (!res.canceled && doc) {
      store.set((s) => ({
        documents: { ...s.documents, [conversationId]: [...(s.documents[conversationId] ?? []), doc] },
      }));
    }
  } catch (err) {
    toast(describeThrown(err).title, "error");
  } finally {
    store.set((s) => ({ attaching: { ...s.attaching, [conversationId]: false } }));
  }
}

// A sent document finished reading: reload the conversation's documents and say what went wrong.
async function applyDocumentRead(doc: DocumentView): Promise<void> {
  await loadDocuments(doc.conversationId);
  const fresh = (store.get().documents[doc.conversationId] ?? []).find((d) => d.id === doc.id);
  if (fresh?.state === "failed") {
    toast(`${fresh.name}: ${fresh.readError ?? "The file could not be read."}`, "error");
  } else if (fresh?.needsClearerCopy) {
    toast(`Upload ${fresh.name} with better quality.`, "error");
  }
}

export async function removeDocument(doc: DocumentView): Promise<void> {
  try {
    await desktopAPI.removeDocument({ id: doc.id });
    store.set((s) => ({
      documents: {
        ...s.documents,
        [doc.conversationId]: (s.documents[doc.conversationId] ?? []).filter((d) => d.id !== doc.id),
      },
    }));
  } catch (err) {
    toast(describeThrown(err).title, "error");
  }
}

export async function openDocument(id: string): Promise<void> {
  try {
    const detail = await desktopAPI.getDocument({ id });
    store.set({ openDocument: detail });
  } catch (err) {
    toast(describeThrown(err).title, "error");
  }
}

export function closeDocument(): void {
  store.set({ openDocument: null });
}

export async function loadConversation(id: string): Promise<void> {
  const seq = (convLoadSeq.get(id) ?? 0) + 1;
  convLoadSeq.set(id, seq);
  const known = store.get().messages[id];
  if (!known) {
    store.set({ loadingConversation: id });
  }
  try {
    const res = await desktopAPI.getConversation({ conversationId: id });
    void loadDocuments(id);
    if (convLoadSeq.get(id) !== seq) {
      return;
    }
    let mergedList: MessageView[] = res.messages;
    store.set((s) => {
      const errors = { ...s.conversationError };
      delete errors[id];
      mergedList = mergeMessages(s.messages[id], res.messages);
      return {
        messages: { ...s.messages, [id]: mergedList },
        questions: { ...s.questions, [id]: res.questions ?? [] },
        events: { ...s.events, [id]: res.events ?? [] },
        conversationError: errors,
        loadingConversation: s.loadingConversation === id ? null : s.loadingConversation,
      };
    });
    const stillStreaming = mergedList.some((m) => m.status === "streaming");
    upsertConversation({ ...res.conversation, activeTurn: stillStreaming });
  } catch (err) {
    if (checkFatal(err)) {
      return;
    }
    store.set((s) => ({
      conversationError: { ...s.conversationError, [id]: describeThrown(err) },
      loadingConversation: s.loadingConversation === id ? null : s.loadingConversation,
    }));
  }
}

// Preserves fresher local streaming text, terminal chat.done status, and newly sent local
// messages when a concurrent GetConversation response carries an older SQLite snapshot.
function mergeMessages(local: MessageView[] | undefined, remote: MessageView[]): MessageView[] {
  if (!local || local.length === 0) {
    return remote;
  }
  const byId = new Map(local.map((m) => [m.id, m]));
  const remoteIds = new Set(remote.map((m) => m.id));
  const merged = remote.map((m) => {
    const l = byId.get(m.id);
    if (!l) {
      return m;
    }
    if (m.status === "streaming" && l.status !== "streaming") {
      return { ...m, text: l.text, status: l.status, updatedAtMs: Math.max(m.updatedAtMs, l.updatedAtMs) };
    }
    if (m.status === "streaming" && l.text.length > m.text.length) {
      return { ...m, text: l.text, status: l.status };
    }
    return m;
  });
  const localOnly = local.filter((l) => !remoteIds.has(l.id));
  if (localOnly.length > 0) {
    return [...merged, ...localOnly].sort((a, b) => a.seq - b.seq);
  }
  return merged;
}

export async function newConversation(): Promise<void> {
  const s = store.get();
  // At most one unstarted conversation exists: reuse it instead of creating another.
  const unstarted = s.conversations.find((c) => !c.started && !c.readOnly);
  if (unstarted) {
    store.set({ route: { view: "agent", conversationId: unstarted.id }, pickerOpen: false });
    focusComposer();
    return;
  }
  try {
    const res = await desktopAPI.createConversation({});
    store.set((st) => ({ messages: { ...st.messages, [res.conversation.id]: [] } }));
    upsertConversation(res.conversation);
    store.set({ route: { view: "agent", conversationId: res.conversation.id }, pickerOpen: false });
    focusComposer();
  } catch (err) {
    if (!checkFatal(err)) {
      toast(describeThrown(err).title, "error");
    }
  }
}

export function focusComposer(): void {
  window.requestAnimationFrame(() => {
    document.getElementById("ta")?.focus();
  });
}

export async function renameConversation(id: string, name: string): Promise<boolean> {
  const trimmed = name.trim();
  if (!trimmed) {
    return false;
  }
  try {
    const res = await desktopAPI.renameConversation({ conversationId: id, name: trimmed });
    upsertConversation(res.conversation);
    return true;
  } catch (err) {
    toast(describeThrown(err).title, "error");
    return false;
  }
}

// setExplainOnly stores the conversation's Explain only switch. A turn reads it when it
// starts, so a change applies from the next message.
export async function setExplainOnly(id: string, on: boolean): Promise<void> {
  try {
    const res = await desktopAPI.setExplainOnly({ conversationId: id, on });
    upsertConversation(res.conversation);
  } catch (err) {
    toast(describeThrown(err).title, "error");
  }
}

// Deletes a conversation; quiet skips the "Conversation deleted." toast when the caller already said so.
export async function deleteConversation(id: string, opts: { quiet?: boolean } = {}): Promise<void> {
  try {
    await desktopAPI.deleteConversation({ conversationId: id });
    store.set((s) => {
      const conversations = s.conversations.filter((c) => c.id !== id);
      const messages = { ...s.messages };
      delete messages[id];
      let route = s.route;
      if (route.view === "agent" && route.conversationId === id) {
        const idx = s.conversations.findIndex((c) => c.id === id);
        const next = conversations[Math.min(idx, conversations.length - 1)];
        route = { view: "agent", conversationId: next?.id ?? null };
      }
      return { conversations, messages, route };
    });
    const r = store.get().route;
    if (r.view === "agent" && r.conversationId) {
      void loadConversation(r.conversationId);
    }
    if (!opts.quiet) {
      toast("Conversation deleted.");
    }
  } catch (err) {
    toast(describeThrown(err).title, "error");
  }
}

// --- Chat ---

// Deltas can arrive before SendChat returns because Go starts the turn before replying.
const earlyDeltas = new Map<number, string>();
const earlyDone = new Map<number, ChatDoneNotice>();

// A send whose reply never reached the page (the bridge call failed in transport) may still
// have started its turn in Go. Retrying the same text with the same requestId lets Go return
// that turn instead of starting a duplicate (Go's SendChat is idempotent per requestId).
const unconfirmedSends = new Map<string, { text: string; requestId: string }>();
// Errors after which the earlier attempt may still be running or saved in Go.
const retryableSendErrors = new Set(["bridge_transport", "invalid_response", "turn_in_progress"]);

// sendMessage sends composer text. It returns false when nothing was sent, including when Go
// asks a contact choice first; the composer then keeps the text. pasted are the strings the
// user pasted into the composer that the text still holds.
export async function sendMessage(conversationId: string, text: string, pasted: string[] = []): Promise<boolean> {
  if (store.get().shortcutReview?.conversationId === conversationId && store.get().shortcutReview?.turnId) {
    store.set({ shortcutReview: null });
  }
  // A new send replaces any open contact choice in this conversation.
  clearContactChoice(conversationId);
  return (await deliver(conversationId, text.trim(), [], undefined, pasted)) === "sent";
}

// chooseContact answers the open contact choice: it sends the same text again with the earlier
// answers plus this one, and closes the panel. An empty contactId means "Someone else".
export async function chooseContact(conversationId: string, contactId: string): Promise<boolean> {
  const pending = store.get().contactChoice[conversationId];
  if (!pending) {
    return false;
  }
  clearContactChoice(conversationId);
  const choices = [...pending.choices, { mention: pending.choice.mention, contactId }];
  const result = await deliver(conversationId, pending.text, choices, pending.requestId, pending.pasted);
  if (result === "sent") {
    // Clear the text that the choice has now sent, but keep anything typed since.
    restoreToComposer(conversationId, "", pending.text);
  }
  return result === "sent";
}

// answerQuestion answers the open question of a conversation with a click on its card: an
// option's index, or "cancel" for Cancel question. Go reads the option it stored, so the page
// sends no value. A typed answer goes through sendMessage like any message.
export async function answerQuestion(conversationId: string, questionId: string, choice: number | "cancel"): Promise<boolean> {
  const s0 = store.get();
  if (s0.sending[conversationId] || s0.conversations.find((c) => c.id === conversationId)?.activeTurn) {
    return false;
  }
  store.set((s) => ({ sending: { ...s.sending, [conversationId]: true }, composerError: null }));
  try {
    const res = await desktopAPI.answerQuestion({
      conversationId,
      questionId,
      ...(choice === "cancel" ? { cancel: true } : { choiceIndex: choice }),
    });
    closeOpenQuestion(conversationId, choice === "cancel" ? { status: "declined" } : { status: "answered", chosen: choice });
    showTurn(conversationId, res.userMessage, res.assistantMessage, false);
    return true;
  } catch (err) {
    if (checkFatal(err)) {
      return false;
    }
    const c = store.get().conversations.find((x) => x.id === conversationId);
    store.set((st) => ({
      sending: { ...st.sending, [conversationId]: false },
      composerError: { conversationId, copy: describeThrown(err, { origin: c?.safeOrigin ?? "", hosted: c?.isHosted ?? false }) },
    }));
    // The page showed a question that Go already closed: read what Go saved.
    if (errorCode(err) === "question_closed") {
      void loadConversation(conversationId);
    }
    return false;
  }
}

// payExternalAddress is the "Pay this address" click on a not-verified address of a reply.
// Go promotes the address after the lookalike check and starts the payment turn, so the
// user never types or pastes the address.
export async function payExternalAddress(conversationId: string, handle: string): Promise<boolean> {
  const s0 = store.get();
  if (s0.sending[conversationId] || s0.conversations.find((c) => c.id === conversationId)?.activeTurn) {
    return false;
  }
  store.set((s) => ({ sending: { ...s.sending, [conversationId]: true }, composerError: null }));
  try {
    const res = await desktopAPI.payExternalAddress({ conversationId, handle });
    if (res.contactChoice) {
      // Go asks for a contact choice first; the address stays promoted, and no turn started.
      store.set((s) => ({ sending: { ...s.sending, [conversationId]: false } }));
      return false;
    }
    showTurn(conversationId, res.userMessage, res.assistantMessage, false);
    return true;
  } catch (err) {
    if (checkFatal(err)) {
      return false;
    }
    const c = store.get().conversations.find((x) => x.id === conversationId);
    store.set((st) => ({
      sending: { ...st.sending, [conversationId]: false },
      composerError: { conversationId, copy: describeThrown(err, { origin: c?.safeOrigin ?? "", hosted: c?.isHosted ?? false }) },
    }));
    return false;
  }
}

// confirmPaymentOffer asks Go to show the native confirmation dialog for an immutable
// external payment offer and simulate/save the PaymentDraft directly without a second LLM turn.
export async function confirmPaymentOffer(conversationId: string, offerId: string): Promise<boolean> {
  store.set(() => ({ composerError: null }));
  try {
    await desktopAPI.confirmPaymentOffer({ conversationId, offerId });
    await loadConversation(conversationId);
    return true;
  } catch (err) {
    if (checkFatal(err)) {
      return false;
    }
    if (errorCode(err) === "canceled") {
      return false;
    }
    const c = store.get().conversations.find((x) => x.id === conversationId);
    store.set(() => ({
      composerError: { conversationId, copy: describeThrown(err, { origin: c?.safeOrigin ?? "", hosted: c?.isHosted ?? false }) },
    }));
    if (errorCode(err) === "offer_closed") {
      void loadConversation(conversationId);
    }
    return false;
  }
}

// dismissPaymentOffer marks a pending payment offer as dismissed so it cannot be reused.
export async function dismissPaymentOffer(conversationId: string, offerId: string): Promise<boolean> {
  try {
    await desktopAPI.dismissPaymentOffer({ conversationId, offerId });
    await loadConversation(conversationId);
    return true;
  } catch (err) {
    if (checkFatal(err)) {
      return false;
    }
    if (errorCode(err) === "offer_closed") {
      void loadConversation(conversationId);
    }
    return false;
  }
}

// triggerFollowUp starts the follow-up turn of one settlement event: Diagnose for a reverted
// payment, Follow up for a confirmed one. Go refuses it with a closed code once a turn runs, a
// question waits, the chat is read-only or the event had its follow-up.
export async function triggerFollowUp(conversationId: string, eventId: string): Promise<boolean> {
  if (store.get().sending[conversationId]) {
    return false;
  }
  store.set((s) => ({ sending: { ...s.sending, [conversationId]: true }, composerError: null }));
  try {
    const res = await desktopAPI.triggerEventFollowUp({ conversationId, eventId });
    showTurn(conversationId, res.userMessage, res.assistantMessage, false);
    store.set((s) => ({
      conversations: s.conversations.map((c) => (c.id === conversationId ? { ...c, followingUp: c.activeTurn } : c)),
    }));
    void refreshEvents(conversationId);
    return true;
  } catch (err) {
    if (checkFatal(err)) {
      return false;
    }
    const c = store.get().conversations.find((x) => x.id === conversationId);
    store.set((st) => ({
      sending: { ...st.sending, [conversationId]: false },
      composerError: { conversationId, copy: describeThrown(err, { origin: c?.safeOrigin ?? "", hosted: c?.isHosted ?? false }) },
    }));
    // The page offered a follow-up that Go no longer starts: read what Go saved.
    void loadConversation(conversationId);
    return false;
  }
}

// refreshEvents reads a conversation's status lines again after Go recorded an event or
// skipped its pending follow-ups.
async function refreshEvents(conversationId: string): Promise<void> {
  try {
    const res = await desktopAPI.getConversation({ conversationId });
    store.set((s) => ({ events: { ...s.events, [conversationId]: res.events ?? [] } }));
  } catch {
    // The next load of the conversation reads them.
  }
}


// closeOpenQuestion shows the conversation's open question as closed once a turn started from
// it, until the next load reads what Go saved.
function closeOpenQuestion(conversationId: string, close: Partial<QuestionView>): void {
  store.set((s) => {
    const list = s.questions[conversationId];
    if (!list?.some((q) => q.status === "open")) {
      return {};
    }
    return { questions: { ...s.questions, [conversationId]: list.map((q) => (q.status === "open" ? { ...q, ...close } : q)) } };
  });
}

function clearContactChoice(conversationId: string): void {
  store.set((s) => {
    if (!s.contactChoice[conversationId]) {
      return {};
    }
    const rest = { ...s.contactChoice };
    delete rest[conversationId];
    return { contactChoice: rest };
  });
}

async function deliver(
  conversationId: string,
  body: string,
  choices: LabelChoice[],
  requestIdOverride?: string,
  pasted: string[] = []
): Promise<"sent" | "asked" | "skipped" | "failed"> {
  const pendingDocs = pendingDocuments(conversationId);
  if (!body && pendingDocs.length === 0) {
    return "skipped";
  }
  const currentState = store.get();
  if (currentState.sending[conversationId]) {
    return "skipped";
  }
  const conv = currentState.conversations.find((c) => c.id === conversationId);
  // A running follow-up turn does not hold the composer: Go stops it for the message.
  if (conv?.activeTurn && !conv.followingUp) {
    return "skipped";
  }
  const wasEmpty = (currentState.messages[conversationId] ?? []).length === 0;
  store.set((s) => ({
    sending: { ...s.sending, [conversationId]: true },
    composerError: null,
  }));
  try {
    const pending = unconfirmedSends.get(conversationId);
    const requestId = requestIdOverride ?? (pending && pending.text === body ? pending.requestId : newRequestId());
    unconfirmedSends.set(conversationId, { text: body, requestId });
    let res;
    try {
      const documentIds = pendingDocuments(conversationId).map((d) => d.id);
      res = await desktopAPI.sendChat({
        conversationId,
        text: body,
        requestId,
        reasoningEffort: getEffort(),
        ...(choices.length ? { choices } : {}),
        ...(documentIds.length ? { documentIds } : {}),
        ...(pasted.length ? { pasted } : {}),
      });
    } catch (err) {
      if (!retryableSendErrors.has(errorCode(err))) {
        unconfirmedSends.delete(conversationId);
      }
      throw err;
    }
    unconfirmedSends.delete(conversationId);
    const contactChoice = res.contactChoice;
    if (contactChoice) {
      // Go asked before starting a turn: no message exists yet, and the panel shows the question.
      store.set((s) => ({
        sending: { ...s.sending, [conversationId]: false },
        contactChoice: { ...s.contactChoice, [conversationId]: { text: body, requestId, choice: contactChoice, choices, pasted } },
      }));
      return "asked";
    }
    // Text sent while a question is open answers it.
    closeOpenQuestion(conversationId, { status: "answered", typed: true });
    void loadDocuments(conversationId);
    showTurn(conversationId, res.userMessage, res.assistantMessage, res.deduplicated);
    if (wasEmpty && conv && conv.name === "New Conversation") {
      const title = titleFromMessage(body);
      if (title) {
        void renameConversation(conversationId, title);
      }
    }
    // The first send binds the destination (DA-11); refresh so the view shows the pinned state.
    void refreshConversations();
    return "sent";
  } catch (err) {
    if (checkFatal(err)) {
      return "failed";
    }
    const s = store.get();
    const c = s.conversations.find((x) => x.id === conversationId);
    store.set((st) => ({
      sending: { ...st.sending, [conversationId]: false },
      composerError: {
        conversationId,
        copy: describeThrown(err, { origin: c?.safeOrigin ?? "", hosted: c?.isHosted ?? false }),
      },
    }));
    if (errorCode(err) === "conversation_read_only") {
      void loadConversation(conversationId);
    } else if (errorCode(err).startsWith("keychain_")) {
      void refreshSettings();
    }
    return "failed";
  }
}

// showTurn adds the two messages of a turn that Go started, with any delta or chat.done that
// arrived before the call returned.
function showTurn(conversationId: string, userMessage: MessageView, started: MessageView, deduplicated: boolean): void {
  let assistant = started;
  const early = earlyDeltas.get(assistant.id);
  if (early) {
    assistant = { ...assistant, text: assistant.text + early };
    earlyDeltas.delete(assistant.id);
  }
  const done = earlyDone.get(assistant.id);
  if (done) {
    assistant = { ...assistant, status: done.status, text: done.text ?? assistant.text };
    earlyDone.delete(assistant.id);
  }
  if (deduplicated || done) {
    // Either an earlier attempt already ran this turn, or it finished before this reply
    // arrived: the saved conversation is the authority for its text.
    void loadConversation(conversationId);
  }
  store.set((s) => {
    const list = (s.messages[conversationId] ?? []).filter((m) => m.id !== userMessage.id && m.id !== assistant.id);
    return {
      ...(s.shortcutReview?.conversationId === conversationId && s.shortcutReview.turnId === null
        ? { shortcutReview: { ...s.shortcutReview, turnId: assistant.turnId, complete: assistant.status === "complete" } } : {}),
      messages: { ...s.messages, [conversationId]: [...list, userMessage, assistant] },
      sending: { ...s.sending, [conversationId]: false },
      conversations: s.conversations.map((c) =>
        c.id === conversationId
          ? { ...c, started: true, activeTurn: assistant.status === "streaming", followingUp: false, updatedAtMs: Date.now() }
          : c
      ),
    };
  });
  if (done) {
    recordDone(done);
  }
}

export async function stopGeneration(conversationId: string): Promise<void> {
  if (store.get().shortcutReview?.conversationId === conversationId) store.set({ shortcutReview: null });
  try {
    await desktopAPI.stopChat({ conversationId });
  } catch (err) {
    toast(describeThrown(err).title, "error");
  }
}

// Opens a new chat with text waiting in the composer, as the reference's prefill does; nothing is sent.
export async function draftInNewChat(text: string): Promise<void> {
  await newConversation();
  const id = activeConversationId();
  if (id) {
    restoreToComposer(id, text);
  }
}

// Starts a checked card request in a fresh chat and preserves its expected payment.
export async function startShortcutPayment(link: IncomingPayment): Promise<void> {
  if (Date.now() >= link.expiresAtMs) throw new Error("The card request expired. Tap the card again.");
  const { conversation } = await desktopAPI.createConversation({ name: "Card payment" });
  upsertConversation(conversation);
  store.set((s) => ({
    messages: { ...s.messages, [conversation.id]: [] },
    route: { view: "agent", conversationId: conversation.id },
    shortcutReview: { conversationId: conversation.id, link, turnId: null, complete: false },
    pickerOpen: false,
  }));
  if (!(await sendMessage(conversation.id, link.request))) {
    store.set({ shortcutReview: null });
    restoreToComposer(conversation.id, link.request);
  }
}

export function restoreToComposer(conversationId: string, text: string, onlyIf?: string): void {
  store.set({ composerRestore: { conversationId, text, nonce: restoreSeq++, ...(onlyIf === undefined ? {} : { onlyIf }) } });
  focusComposer();
}

export function clearComposerRestore(nonce: number): void {
  store.set((s) => (s.composerRestore?.nonce === nonce ? { composerRestore: null } : {}));
}

function applyDelta(conversationId: string, messageId: number, delta: string): void {
  const list = store.get().messages[conversationId];
  const idx = list ? list.findIndex((m) => m.id === messageId) : -1;
  if (!list || idx < 0) {
    earlyDeltas.set(messageId, (earlyDeltas.get(messageId) ?? "") + delta);
    return;
  }
  const next = list.slice();
  const msg = next[idx];
  if (!msg) {
    return;
  }
  next[idx] = { ...msg, text: msg.text + delta };
  store.set((s) => ({ messages: { ...s.messages, [conversationId]: next } }));
}

function recordDone(n: ChatDoneNotice): void {
  store.set((s) => {
    const turnErrors = { ...s.turnErrors };
    if (n.errorCode) {
      turnErrors[n.messageId] = { code: n.errorCode, message: n.errorMessage ?? "", historyWriteFailed: n.historyWriteFailed === true };
    } else if (n.historyWriteFailed) {
      turnErrors[n.messageId] = { code: "", message: "", historyWriteFailed: true };
    }
    const pending = s.shortcutReview;
    return { turnErrors, ...(pending?.conversationId === n.conversationId && pending.turnId === n.turnId
      ? { shortcutReview: n.status === "complete" ? { ...pending, complete: true } : null } : {}) };
  });
}

function applyDone(n: ChatDoneNotice): void {
  const s0 = store.get();
  const list = s0.messages[n.conversationId];
  const idx = list ? list.findIndex((m) => m.id === n.messageId) : -1;
  if (!list || idx < 0) {
    if (s0.sending[n.conversationId]) {
      // SendChat has not returned yet; sendMessage merges this when it does.
      earlyDone.set(n.messageId, n);
    } else {
      earlyDeltas.delete(n.messageId);
      if (list) {
        // A turn this page never saw start (its SendChat reply was lost) finished in an open
        // conversation: read the saved conversation so it appears.
        void loadConversation(n.conversationId);
      }
    }
  } else {
    const next = list.slice();
    const msg = next[idx];
    if (msg) {
      // The final text went through Go's reply screen; it replaces what was streamed.
      next[idx] = { ...msg, text: n.text ?? msg.text, status: n.status, updatedAtMs: Date.now() };
    }
    store.set((s) => ({ messages: { ...s.messages, [n.conversationId]: next } }));
    // Deltas pushed while the page was reloading never reached it; the saved reply is complete.
    void loadConversation(n.conversationId);
  }
  recordDone(n);
  clearStep(n.turnId);
  if (activeConversationId() === n.conversationId) {
    store.set((s) => ({ turnAnnouncement: { text: announcementFor(n), seq: s.turnAnnouncement.seq + 1 } }));
  }
  store.set((s) => ({
    conversations: sortConversations(
      s.conversations.map((c) =>
        c.id === n.conversationId ? { ...c, activeTurn: false, followingUp: false, updatedAtMs: Date.now() } : c
      )
    ),
  }));
}

function applyStep(turnId: string, label: string): void {
  store.set((s) => ({ turnSteps: { ...s.turnSteps, [turnId]: label } }));
}

function clearStep(turnId: string): void {
  store.set((s) => {
    if (!(turnId in s.turnSteps)) {
      return {};
    }
    const turnSteps = { ...s.turnSteps };
    delete turnSteps[turnId];
    return { turnSteps };
  });
}

function announcementFor(n: ChatDoneNotice): string {
  switch (n.status) {
    case "complete":
      return n.historyWriteFailed ? "Reply finished, but it could not be saved." : "Reply finished.";
    case "stopped":
      return "Reply stopped.";
    default:
      return `Reply failed. ${describeError(n.errorCode ?? "", n.errorMessage ?? "").title}`;
  }
}

// settlementText names the outcome a tracking notice reports, or null for a
// state the chat does not mention, such as a wallet that has not answered yet.
function settlementText(n: PaymentTrackingNotice): string | null {
  if (n.revivedAfterRejection) {
    return "Your wallet sent the payment after all";
  }
  if (n.receiptStatus) {
    return n.receiptStatus === "reverted" ? "Payment failed on chain" : "Payment settled";
  }
  switch (n.state) {
    case "submitted":
      return outcomeLabel(n.outcome) ?? "Payment submitted";
    case "replaced":
      return outcomeLabel(n.outcome) ?? "Replaced by another transaction";
    case "not_sent":
      return "Payment not sent";
    case "dropped":
    case "cancelled":
      return endedPaymentText(n.state);
    default:
      return null;
  }
}

// endedPaymentText names a payment that ended without a receipt.
export function endedPaymentText(state: EndedPayment["state"]): string {
  return state === "dropped"
    ? "Payment not found on chain. Your wallet did not send it, or the network dropped it."
    : "Payment cancelled";
}

// outcomeLabel names what took a payment's nonce in the wallet.
export function outcomeLabel(outcome: string | undefined): string | null {
  switch (outcome) {
    case "sped_up":
      return "Sped up";
    case "cancelled_in_wallet":
      return "Cancelled in your wallet";
    case "replaced_by_other":
      return "Replaced by another transaction";
    default:
      return null;
  }
}

function applySettlement(n: PaymentTrackingNotice): void {
  const ended = n.state === "dropped" || n.state === "cancelled" ? n.state : null;
  if (ended && !n.receiptStatus && !store.get().endedPayments.some((p) => p.reviewId === n.reviewId)) {
    store.set((s) => ({ endedPayments: [...s.endedPayments, { reviewId: n.reviewId, state: ended, ...(n.txHash ? { txHash: n.txHash } : {}) }] }));
  }
  const text = settlementText(n);
  if (!text) {
    return;
  }
  store.set((s) => {
    const settlements = { ...s.settlements };
    for (const id of n.conversationIds) {
      const lines = settlements[id] ?? [];
      if (lines.some((l) => l.reviewId === n.reviewId && l.text === text)) {
        continue;
      }
      const hash = n.replacedBy ?? n.txHash;
      settlements[id] = [...lines, { reviewId: n.reviewId, state: n.receiptStatus ?? n.state, text, ...(hash ? { txHash: hash } : {}), ...(n.outcome ? { outcome: n.outcome } : {}), ...(n.replacedBy ? { replacedBy: n.replacedBy } : {}) }];
    }
    return { settlements };
  });
}

// applySequenceStopped keeps the allowance that stopped calls left open, once per
// sequence, and says where to revoke it.
function applySequenceStopped(n: SequenceStoppedNotice): void {
  const left = n.leftover;
  if (!left || store.get().leftovers.some((l) => l.sequenceId === n.sequenceId)) {
    return;
  }
  store.set((s) => ({ leftovers: [...s.leftovers, { ...left, sequenceId: n.sequenceId }] }));
  toast("Some calls stopped part way, and an allowance is still open. Revoke it on the Wallet page.");
}

export function markLeftoverRevoking(sequenceId: string, revokeActionId: string): void {
  store.set((s) => ({
    leftovers: s.leftovers.map((l) => (l.sequenceId === sequenceId ? { ...l, revokePending: true, revokeActionId } : l)),
  }));
}

// A typed call is on chain once a block includes it (internal/attempt).
export function callLanded(state: string): boolean {
  return state === "included" || state === "confirmed" || state === "final";
}

// A typed call ended without taking effect. A call the wallet reported as not sent can
// still land at its nonce while Go watches it, and then it is pending again.
export function callFailed(state: string): boolean {
  return state === "not_sent" || state === "reverted" || state === "dropped" || state === "replaced" || state === "cancelled";
}

// revokeFailureText says why a revoke ended without taking effect.
export function revokeFailureText(state: string): string {
  switch (state) {
    case "not_sent":
      return "Your wallet did not send the revoke.";
    case "reverted":
      return "The revoke failed on chain.";
    case "dropped":
      return "The network dropped the revoke.";
    case "replaced":
      return "Another transaction took the place of the revoke in your wallet.";
    default:
      return "The revoke was cancelled.";
  }
}

// applyCallStatus follows the revoke of a leftover allowance: it leaves the list once the
// revoke is on chain, and offers Revoke again when the revoke ended without effect.
function applyCallStatus(n: CallStatusNotice): void {
  applyPausedRevoke(n);
  const entry = store.get().leftovers.find((l) => l.revokeActionId === n.id);
  if (!entry) {
    return;
  }
  const spender = entry.spenderName || entry.spender;
  if (callLanded(n.state)) {
    store.set((s) => ({ leftovers: s.leftovers.filter((l) => l.revokeActionId !== n.id) }));
    toast(`Revoked. ${spender} can no longer spend your ${entry.tokenSymbol}.`);
    return;
  }
  const pending = !callFailed(n.state);
  if (entry.revokePending === pending) {
    return;
  }
  store.set((s) => ({ leftovers: s.leftovers.map((l) => (l.revokeActionId === n.id ? { ...l, revokePending: pending } : l)) }));
  if (!pending) {
    toast(`${revokeFailureText(n.state)} ${spender} can still spend your ${entry.tokenSymbol}.`, "error");
  }
}

// applySequencePaused keeps the latest pause of each sequence, and says where to answer it
// the first time.
function applySequencePaused(n: SequencePausedNotice): void {
  const known = store.get().pausedSequences.some((p) => p.sequenceId === n.sequenceId);
  store.set((s) => ({ pausedSequences: [...s.pausedSequences.filter((p) => p.sequenceId !== n.sequenceId), { ...n }] }));
  if (!known) {
    toast("Calls sent one at a time are waiting for you. Review the next one or cancel on the Wallet page.");
  }
}

export function clearPausedSequence(sequenceId: string): void {
  store.set((s) => ({ pausedSequences: s.pausedSequences.filter((p) => p.sequenceId !== sequenceId) }));
}

export function markPausedRevoking(sequenceId: string, revokeActionId: string): void {
  store.set((s) => ({
    pausedSequences: s.pausedSequences.map((p) => (p.sequenceId === sequenceId ? { ...p, revokePending: true, revokeActionId } : p)),
  }));
}

// applyPausedRevoke follows the revoke of an allowance that waiting calls hold open: once it
// lands the allowance is gone from the card, and once it fails Revoke comes back.
function applyPausedRevoke(n: CallStatusNotice): void {
  const entry = store.get().pausedSequences.find((p) => p.revokeActionId === n.id);
  const left = entry?.leftover;
  if (!entry || !left) {
    return;
  }
  const spender = left.spenderName || left.spender;
  const update = (change: Partial<PausedEntry>) =>
    store.set((s) => ({ pausedSequences: s.pausedSequences.map((p) => (p.revokeActionId === n.id ? { ...p, ...change } : p)) }));
  if (callLanded(n.state)) {
    store.set((s) => ({
      pausedSequences: s.pausedSequences.map((p) => {
        if (p.revokeActionId !== n.id) {
          return p;
        }
        const { leftover: _gone, revokePending: _done, ...rest } = p;
        return rest;
      }),
    }));
    toast(`Revoked. ${spender} can no longer spend your ${left.tokenSymbol}.`);
    return;
  }
  if (callFailed(n.state) && entry.revokePending) {
    update({ revokePending: false });
    toast(`${revokeFailureText(n.state)} ${spender} can still spend your ${left.tokenSymbol}.`, "error");
  }
}

// --- Notices ---

let unsubscribe: (() => void) | null = null;

// Popups for events the user should act on or know about at once: a triggered order
// (one click prepares its fill) and contract watcher alerts that matter, such as an
// expected payment that arrived.
// Alert IDs already shown as a popup, so the notice and the catch-up check never show
// one twice.
const poppedAlerts = new Set<number>();

// Orders already offered in the order-ready strip.
const poppedOrders = new Set<string>();

function popupFill(orderId: string): void {
  if (poppedOrders.has(orderId)) return;
  poppedOrders.add(orderId);
  // The order-ready strip (OrderReadyStrip in App.tsx) is the one place a triggered order is
  // offered; this catch-up only shows it for an order whose notice was missed.
  if (!store.get().readyOrder) {
    store.set({ readyOrder: { id: orderId, review: false } });
  }
}

function popupAlert(id: number, kind: string, severity: string, message: string): void {
  if (poppedAlerts.has(id)) return;
  if (!kind.startsWith("payment_") && severity !== "warning" && severity !== "critical") return;
  poppedAlerts.add(id);
  // A payment shows in Transactions; a venue hold is lifted on the Wallet page.
  const payment = kind.startsWith("payment_");
  toast(message, severity === "critical" ? "error" : "neutral", payment
    ? { label: "View", run: () => navigate({ view: "overview", tab: "portfolio" }) }
    : { label: "Open wallet", run: () => navigate({ view: "wallet" }) });
}

// A notice can arrive while the window is still starting and miss its listener, so the
// app also checks every 15 s for triggered orders and new expected-payment alerts, and
// pops up any it has not shown. Only alerts from the last 10 minutes pop up, so an old one never surprises.
let alertCatchUp: number | null = null;
function startAlertCatchUp(): void {
  if (alertCatchUp !== null) return;
  const check = async () => {
    // A triggered order waits for the user, so it is offered whenever it is found.
    try {
      const { orders } = await desktopAPI.listOrders();
      for (const o of orders) if (o.state === "triggered") popupFill(o.id);
    } catch {
      // No network or wallet yet: the next check tries again.
    }
    try {
      const { alerts } = await desktopAPI.listWatchAlerts(true);
      const since = Date.now() - 10 * 60_000;
      for (const a of [...alerts].reverse()) {
        if (a.kind.startsWith("payment_") && a.createdMs >= since) popupAlert(a.id, a.kind, a.severity, a.message);
      }
    } catch {
      // No wallet yet, or the bridge is busy: the next check tries again.
    }
  };
  void check();
  alertCatchUp = window.setInterval(() => void check(), 15_000);
}

function popupNotice(n: { kind: string; payload?: unknown }): void {
  const p = (n.payload ?? {}) as Record<string, unknown>;
  // trade.triggered sets the order-ready strip in App.tsx; marking it here keeps the
  // 15 s catch-up from offering the same order again.
  if (n.kind === "trade.triggered" && typeof p.orderId === "string") {
    poppedOrders.add(p.orderId);
  }
  if (n.kind === "watch.alert" && typeof p.message === "string" && typeof p.id === "number") {
    popupAlert(p.id, String(p.kind ?? ""), String(p.severity ?? ""), p.message);
  }
  // A sent shield or private transfer finished: Railgun's check passed, or it failed.
  if (n.kind === "railgun.finished" && typeof p.text === "string") {
    toast(p.text, p.ok === true ? "neutral" : "error", { label: "Open", run: () => navigate({ view: "settings" }) });
  }
}

export function startNoticeListener(): void {
  if (unsubscribe) {
    return;
  }
  subscribeNotices(popupNotice);
  unsubscribe = subscribeAppNotices((n) => {
    switch (n.kind) {
      case "chat.delta":
        applyDelta(n.payload.conversationId, n.payload.messageId, n.payload.delta);
        break;
      case "chat.done":
        applyDone(n.payload);
        break;
      case "chat.step":
        applyStep(n.payload.turnId, n.payload.label);
        break;
      case "chat.compacting": {
        const { conversationId, active } = n.payload;
        store.set((s) => ({ compacting: { ...s.compacting, [conversationId]: active } }));
        break;
      }
      case "chat.event":
      case "chat.follow_up_skipped":
        if (store.get().messages[n.payload.conversationId]) {
          void refreshEvents(n.payload.conversationId);
        }
        break;
      case "chat.follow_up": {
        const id = n.payload.conversationId;
        store.set((s) => ({ conversations: s.conversations.map((c) => (c.id === id ? { ...c, activeTurn: true, followingUp: true } : c)) }));
        // An open chat loads the turn to show it stream.
        if (store.get().messages[id]) {
          void loadConversation(id);
        }
        break;
      }
      case "wallet.updated":
        void refreshWallet();
        break;
      case "wallet.result":
        store.set({ walletOutcome: n.payload });
        void refreshWallet();
        break;
      case "payment.status_updated":
      case "payment.receipt":
        applySettlement(n.payload);
        break;
      case "call.sequence_stopped":
        applySequenceStopped(n.payload);
        break;
      case "call.sequence_paused":
        applySequencePaused(n.payload);
        break;
      case "call.status_updated":
        applyCallStatus(n.payload);
        break;
      case "grant.autopay":
        store.set({ autopay: n.payload });
        break;
      case "grant.payment": {
        const n2 = n.payload;
        const what = "Scheduled grant payment";
        if (n2.txHash) {
          toast(`${what} ${n2.status}. ${n2.txHash}`);
        } else {
          const text = `${what} not sent${n2.code ? ` (${n2.code})` : ""}. ${n2.message ?? ""}`.trim();
          toast(text, "error");
          console.warn("[grant.payment]", n2);
        }
        break;
      }
      case "document.read":
        void applyDocumentRead(n.payload.document);
        break;
      case "payment_offer.updated":
        if (activeConversationId() === n.payload.offer.conversationId) {
          void loadConversation(n.payload.offer.conversationId);
        }
        break;
      case "health.pong":
        break;
    }
  });
}

// --- Model picker ---

export function setPickerOpen(open: boolean): void {
  store.set({ pickerOpen: open });
}

// True while the Agent view shows the hero: no chat is open, or the open chat has no messages yet. A chat id that no longer exists is not empty.
export function isEmptyChat(s: AppState, conversationId: string | null): boolean {
  if (!conversationId) return true;
  if (!s.conversations.some((c) => c.id === conversationId)) return false;
  const messages = s.messages[conversationId];
  return messages !== undefined && messages.length === 0;
}

export function activeConversationId(): string | null {
  const r = store.get().route;
  return r.view === "agent" ? r.conversationId : null;
}
