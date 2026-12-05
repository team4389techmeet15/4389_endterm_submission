import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type RailgunOperationView, type RailgunWalletView } from "../../bridge/api";
import { shortAddress } from "../../lib/format";
import { useStore } from "../../lib/store";
import { navigate, store } from "../../state/app";
import { Button } from "../../ui/controls";
import { IOk, IShield, IWarn } from "../icons";
import { rpcErrorText } from "../rpcError";
import { rowsNow } from "./privateWalletRows";

type Tone = "run" | "ok" | "paused" | "fail";

interface RowState {
  title: string;
  detail: string;
  /** 0 to 100, or null for work that reports no percentage (a moving bar). */
  percent: number | null;
  /** The percent marks a stage of a shield or transfer, not measured progress: no number shows. */
  stage?: boolean;
  tone: Tone;
}

// syncState reads the private wallet's sync from the same Go view the Settings card shows.
export function syncState(view: RailgunWalletView, browserOpen: boolean): RowState | null {
  if (!view.supported || !view.enabled || !view.exists) return null;
  // A running sync shows first, so the routine 5-minute sync of a synced wallet is visible too.
  if (view.engine?.syncing) {
    const percent = Math.max(0, Math.min(100, Math.round(view.engine.percent)));
    return { title: "Syncing private wallet", detail: view.engine.detail || "Scanning Railgun history on Sepolia", percent, tone: "run" };
  }
  if (view.scanComplete) {
    const at = view.syncedAtMs ? ` · last scan ${new Date(view.syncedAtMs).toLocaleTimeString()}` : "";
    return { title: "Private wallet synced", detail: `Balances are from the last scan${at}`, percent: 100, tone: "ok" };
  }
  if (browserOpen) {
    return { title: "Syncing private wallet", detail: "Scanning in the browser page. Keep it open until it reports back.", percent: null, tone: "run" };
  }
  if (view.scanPercent >= 0) {
    return { title: `Sync paused at ${view.scanPercent}%`, detail: "Balances are unknown until it finishes. The next sync continues from here.", percent: view.scanPercent, tone: "paused" };
  }
  if (view.engine && !view.engine.running) {
    return { title: "Starting private wallet sync", detail: "The background sync is starting.", percent: null, tone: "run" };
  }
  return { title: "Private wallet not synced yet", detail: "Balances are unknown until the first sync finishes.", percent: 0, tone: "paused" };
}

// operationState reads the newest shield or private transfer, as Go follows it.
export function operationState(op: RailgunOperationView, syncedAtMs: number | undefined): RowState {
  const what = `${op.kind === "shield" ? "Shield" : "Private transfer"}${op.amount ? ` of ${op.amount} ${op.asset ?? ""}`.trimEnd() : ""}`;
  const message = op.message ?? "";
  switch (op.state) {
    // Each stage fills the bar a step further, so it moves only when the stage changes.
    case "running":
      return { title: `Preparing ${what.toLowerCase()}`, detail: message || "Building the transaction.", percent: 10, stage: true, tone: "run" };
    case "waiting_wallet":
      return { title: `${what}: confirm in your wallet`, detail: message || "Approve it in the browser wallet.", percent: 30, stage: true, tone: "run" };
    case "sent":
      return { title: `${what} sent`, detail: message || "Waiting for the network.", percent: 55, stage: true, tone: "run" };
    case "mined":
      return { title: `${what}: waiting for Railgun's check`, detail: message || "Waiting for Railgun's Proof of Innocence check.", percent: 80, stage: true, tone: "run" };
    case "done": {
      const pending = !syncedAtMs || (op.endedAtMs ?? 0) > syncedAtMs;
      return { title: `${what} done`, detail: pending ? "Your private balance shows it after the next sync." : message || "It is in your private balance.", percent: 100, tone: "ok" };
    }
    default:
      return { title: `${what} ${op.state === "unknown" ? "was not mined" : "failed"}`, detail: message || "Nothing was added to your private balance.", percent: 100, tone: "fail" };
  }
}

export function SyncRow({ state, children }: { state: RowState; children?: preact.ComponentChildren }) {
  const value = state.percent === null ? undefined : state.percent;
  const icon = state.tone === "ok" ? <IOk /> : state.tone === "fail" ? <IWarn /> : <IShield />;
  return (
    <div class={`txmini rg-sync ${state.tone}`} data-railgun-sync={state.tone}>
      <span class="rg-ic" aria-hidden="true">{icon}</span>
      <span class="ti">
        <b>{state.title}</b>
        <small role="status" aria-live="polite">{state.detail}</small>
      </span>
      <span class="tm-r">
        {state.percent !== null && !state.stage && state.tone !== "ok" && state.tone !== "fail" && <b>{state.percent}%</b>}
        {children}
      </span>
      <span class={`tm-bar${state.tone === "ok" ? " ok" : state.tone === "fail" ? " no" : ""}${state.percent === null ? " ind" : ""}`}
        role="progressbar" aria-label={state.title} aria-valuemin={0} aria-valuemax={100} aria-valuenow={value}
        aria-valuetext={value === undefined ? "In progress" : `${value}%`}>
        <i style={value === undefined ? undefined : { width: `${value}%` }} />
      </span>
    </div>
  );
}

// The private wallet's live state under the latest reply that used it, when it is news: a
// shield or private transfer of this turn or still moving, and a sync that is not done. It
// reads Go's view every 2 s while either moves. sinceMs is when the reply's question was sent.
export function RailgunSyncCard({ sinceMs }: { sinceMs: number }) {
  const browserOp = useStore(store, (s) => s.wallet?.activeOperation?.kind === "railgun");
  const outcome = useStore(store, (s) => s.walletOutcome?.operationId);
  const connected = useStore(store, (s) => s.wallet?.address);
  const [view, setView] = useState<RailgunWalletView | null>(null);
  const [tick, setTick] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // A row stays once shown, so a sync or shield is seen through to its end.
  const shown = useRef({ op: false, sync: false });

  useEffect(() => {
    let active = true;
    desktopAPI.getRailgunWallet().then((next) => { if (active) setView(next); }, () => {});
    return () => { active = false; };
  }, [tick, outcome, browserOp]);

  const settled = !!view?.scanComplete && !view.engine?.syncing && (!view.operation || !!view.operation.endedAtMs);
  useEffect(() => {
    if (settled) return;
    const id = window.setInterval(() => setTick((t) => t + 1), 2000);
    return () => window.clearInterval(id);
  }, [settled]);

  const sync = view ? syncState(view, browserOp) : null;
  if (!view || !sync) return null;
  const now = rowsNow(view, sinceMs, browserOp);
  shown.current = { op: shown.current.op || now.op, sync: shown.current.sync || now.sync };
  if (!shown.current.op && !shown.current.sync) return null;

  async function syncAgain(): Promise<void> {
    setBusy(true);
    setError("");
    try {
      await desktopAPI.railgunSync();
      setTick((t) => t + 1);
    } catch (err) {
      setError(rpcErrorText(err));
    } finally {
      setBusy(false);
    }
  }

  let op = view.operation && shown.current.op ? operationState(view.operation, view.syncedAtMs) : null;
  // Name the account the wallet must switch to: the message itself holds no address.
  if (op && view.operation?.code === "signer_mismatch" && connected) {
    op = { ...op, detail: `${op.detail} Connected account: ${shortAddress(connected)}.` };
  }
  const syncRow = error ? { ...sync, detail: error } : sync;
  return (
    <div class="rg-card">
      {op && <SyncRow state={op} />}
      {shown.current.sync && <SyncRow state={syncRow}>
        {sync.tone === "paused" && !browserOp && (
          <Button size="sm" busy={busy} disabled={busy} onClick={() => void syncAgain()}>Sync</Button>
        )}
        {sync.tone === "ok" && <Button size="sm" variant="quiet" onClick={() => navigate({ view: "settings" })}>Open</Button>}
      </SyncRow>}
    </div>
  );
}
