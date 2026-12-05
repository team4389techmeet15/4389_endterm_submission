import { TitleInfo } from "../ui/controls";
import { Fragment } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, subscribeAppNotices, type GrantView, type X402ConsentView, type X402PaymentView } from "../bridge/api";
import { useStore } from "../lib/store";
import { callFailed, callLanded, draftInNewChat, refreshWallet, revokeFailureText, store } from "../state/app";
import { addDecimals, groupDecimal, isL2Chain, short } from "../lib/format";
import { AllowancesSection } from "./AllowancesSection";
import { Button } from "./Button";
import { copyText } from "./copy";
import { DueForm, DueSummary, X402Summary, type DuePayments } from "./GrantPayments";
import { GrantCard, GrantRecord } from "./GrantCards";
import { isActive } from "./ComposerChips";
import { GrantForm, dtLocal, draftComplete, hasPeriod, type GrantDraft } from "./GrantForm";
import { ICopy, IOk, IPlus } from "./icons";
import { rpcErrorText } from "./rpcError";

type GrantList = Awaited<ReturnType<typeof desktopAPI.listGrants>>;

const DAY_MS = 864e5;
// Same cap autopay uses for unattended grant payments (autopayFeeCapETH).
const DEFAULT_FEE_CAP = "0.005";
let pendingRecipient = "";

// Opens the grant form on the Grants page with a recipient filled in, as the reference's V.grantDraft does.
export function requestGrantDraft(recipient: string): void {
  pendingRecipient = recipient;
}

function newDraft(): GrantDraft {
  const recipient = pendingRecipient;
  pendingRecipient = "";
  return { kind: "periodic", asset: "ETH", recipient, amount: "", hours: "24", expiry: dtLocal(Date.now() + 30 * DAY_MS) };
}

// Grant state and every bridge call the page makes, kept apart from how the page looks.
function useGrants() {
  const chainId = useStore(store, (s) => s.settings?.rpcs.find((rpc) => rpc.isActive)?.chainId);
  const l2 = isL2Chain(chainId);
  const outcome = useStore(store, (s) => s.walletOutcome);
  const activeOperation = useStore(store, (s) => s.wallet?.activeOperation);
  const [grants, setGrants] = useState<GrantList | null>(null);
  const [x402Payments, setX402Payments] = useState<X402PaymentView[]>([]);
  const [x402Consents, setX402Consents] = useState<X402ConsentView[]>([]);
  const [payments, setPayments] = useState<DuePayments | null>(null);
  const [refresh, setRefresh] = useState(0);
  const [busy, setBusy] = useState("");
  const [loadError, setLoadError] = useState("");
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  const grantsRef = useRef(grants);
  grantsRef.current = grants;
  const revokeStates = useRef(new Map<string, string>());

  // A grant revoke that lands or ends without effect posts call.status_updated with no wallet answer, so the list is read again then.
  useEffect(() => subscribeAppNotices((n) => {
    if (n.kind === "x402.updated" || n.kind === "grant.payment" || n.kind === "payment.receipt") {
      setRefresh((next) => next + 1);
      return;
    }
    if (n.kind !== "call.status_updated" || n.payload.kind !== "disable_grant") return;
    const call = n.payload;
    const ended = callLanded(call.state) || callFailed(call.state);
    if (!ended || revokeStates.current.get(call.id) === call.state || !grantsRef.current?.grants.some((g) => g.id === call.grantId)) return;
    revokeStates.current.set(call.id, call.state);
    setRefresh((next) => next + 1);
    if (callFailed(call.state)) {
      setStatus("");
      setError(`${revokeFailureText(call.state)} The grant can still pay.`);
    } else {
      setError("");
      setStatus("The grant revoke is on chain.");
    }
  }), []);

  useEffect(() => {
    let active = true;
    setLoadError("");
    desktopAPI.listX402Payments().then((result) => {
      if (active) {
        setX402Payments(result.payments);
        setX402Consents(result.consents);
      }
    }).catch(() => undefined);
    desktopAPI.listGrants().then((result) => {
      if (active) setGrants(result);
    }).catch((err: unknown) => {
      if (active) setLoadError(rpcErrorText(err));
    });
    return () => { active = false; };
  }, [refresh, outcome?.operationId, outcome?.status, activeOperation?.operationId, chainId]);

  async function run(action: string, effect: () => Promise<void>): Promise<boolean> {
    setBusy(action);
    setError("");
    setStatus("");
    try {
      await effect();
      return true;
    } catch (err) {
      setError(rpcErrorText(err));
      return false;
    } finally {
      setRefresh((next) => next + 1);
      setBusy("");
    }
  }

  async function request(draft: GrantDraft): Promise<boolean> {
    const expiresAt = Math.floor(new Date(draft.expiry).getTime() / 1000);
    const periodSeconds = hasPeriod(draft.kind) ? Number(draft.hours) * 3600 : undefined;
    if (!Number.isSafeInteger(expiresAt) || expiresAt <= 0) {
      setError("Choose a valid expiry.");
      return false;
    }
    if (periodSeconds !== undefined && (!/^[0-9]+$/.test(draft.hours) || !Number.isSafeInteger(periodSeconds) || periodSeconds < 3600)) {
      setError("Enter an interval in whole hours.");
      return false;
    }
    const x402 = draft.kind === "x402";
    return run("request", async () => {
      store.set({ walletOutcome: null });
      const result = await desktopAPI.requestGrant({
        asset: x402 ? "USDC" : draft.asset, recipient: x402 ? "" : draft.recipient, amount: draft.amount, expiresAt,
        ...(x402 ? { kind: "x402" as const } : {}),
        ...(periodSeconds !== undefined ? { periodSeconds } : {}),
      });
      if (result.operation) {
        setStatus("Compare the matching code above with the browser page before approving.");
        await refreshWallet();
      }
    });
  }

  async function verify(operationId: string) {
    await run(operationId, async () => {
      const result = await desktopAPI.trackGrant({ operationId });
      if (result.status === "verified") setStatus("Grant verified and saved.");
      else if (result.status === "waiting") setStatus("Waiting for the wallet response.");
      else setStatus(`Wallet grant request ${result.status}.`);
    });
  }

  async function revoke(grantId: string) {
    await run("revoke:" + grantId, async () => {
      store.set({ walletOutcome: null });
      const { queued } = await desktopAPI.revokeGrant({ grantId });
      setStatus(queued
        ? "Another wallet request is still open. This revoke opens in your wallet, after its own dialog, once that one is on chain."
        : "Compare the matching code above with the browser page before approving the revoke.");
      await refreshWallet();
    });
  }

  async function payDue(feeCapEth: string) {
    await run("pay", async () => {
      setPayments(null);
      const result = await desktopAPI.payDue({ feeCapEth });
      if (!result.canceled) setPayments(result);
    });
  }

  const removeConsent = (id: string) => run(id, async () => {
    await desktopAPI.removeX402Consent(id);
    setX402Consents((current) => current.filter((consent) => consent.id !== id));
  });
  return { grants, l2, x402Payments, x402Consents, removeConsent, payments, busy, loadError, error, status, activeOperation, request, verify, revoke, payDue, reload: () => setRefresh((n) => n + 1) };
}

type Grants = ReturnType<typeof useGrants>;

function plural(n: number, word: string): string {
  return `${n} ${word}${n === 1 ? "" : "s"}`;
}

// The four key figures use approved limits until price, scheduling and fee-balance data are available.
function KeyStrip({ list }: { list: GrantView[] }) {
  const active = list.filter(isActive);
  const allowances = active.filter((g) => g.kind === "allowance");
  const assets = [...new Set(allowances.map((g) => g.asset))];
  const limits = assets.map((asset) => [asset, addDecimals(allowances.filter((g) => g.asset === asset).map((g) => g.amount))] as const);
  return (
    <div class="kstrip" style={{ marginTop: "28px" }}>
      <div class="kmain">
        <small>Allowance limits</small>
        <div class="big">
          {limits.length ? limits.map(([asset, total]) => <Fragment key={asset}>{groupDecimal(total)}<span>{asset}</span></Fragment>) : "0"}
        </div>
        <em>across {plural(allowances.length, "allowance")}</em>
      </div>
      <div class="kpi"><small>Active grants</small><b>{active.length}</b><em>{list.length - active.length} ended or revoked</em></div>
      <div class="kpi"><small>Next automated payment</small><b>—</b><em>next due time not reported</em></div>
      <div class="kpi"><small>Delegate fee balance</small><b>—</b><em>not shown yet</em></div>
    </div>
  );
}

// The reference's "Waiting for you": grant requests the browser wallet has not yet answered or Go has not yet verified.
function WaitingSection({ g }: { g: Grants }) {
  const pending = g.grants?.pending ?? [];
  const waiting = pending.filter((entry) => entry.status === "waiting" || entry.status === "returned");
  const title = (
    <>
      Waiting for you{waiting.length > 0 && <span class="gcount w">{waiting.length}</span>}
    </>
  );
  return (
    <section class="gsec">
      <div class="gsec-h">
        <div><h4>{title}</h4><p>Grant requests outside what you approved. Nothing is active until you approve and Go verifies it.</p></div>
      </div>
      <div class="gsec-b">
        {waiting.length ? waiting.map((entry) => (
          <div class="prop" key={entry.operationId}>
            <div class="t">
              Grant request {short(entry.operationId)}
              <small>{entry.status === "waiting" ? "Waiting for permission in your browser wallet." : "The wallet answered. Verify it to save the grant."}</small>
            </div>
            {entry.status === "returned" && (
              <Button sm variant="pri" disabled={!!g.busy} onClick={() => void g.verify(entry.operationId)}>
                {g.busy === entry.operationId ? "Verifying…" : "Verify wallet grant"}
              </Button>
            )}
          </div>
        )) : (
          <div class="gcard gempty"><IOk size={14} /><span>Nothing waiting. Requests that need your wallet will show up here.</span></div>
        )}
      </div>
    </section>
  );
}

// The reference's "Delegate key" card. Top up opens a chat with the transfer to the delegate written out, as Contacts' Pay does.
function DelegateSection({ list }: { list: GrantView[] }) {
  const active = list.filter(isActive);
  const delegate = list.find((g) => g.delegate)?.delegate ?? "";
  return (
    <section class="gsec">
      <div class="gsec-h">
        <div><h4>Delegate key</h4><p>Pays only within the grants you approved, and covers network fees from its own ETH.</p></div>
        <Button sm id="topUp" disabled={!delegate} onClick={() => void draftInNewChat(`Send 0.01 ETH to ${delegate}`)}>Top up 0.01 ETH</Button>
      </div>
      <div class="gsec-b">
        <div class="gcard">
          <div class="gh">
            <span class="mono" style={{ fontSize: "13px" }}>{delegate ? short(delegate) : "No delegate yet"}</span>
            {delegate && (
              <button type="button" class="xbtn" style={{ width: "26px", height: "26px" }} aria-label="Copy delegate address"
                onClick={() => void copyText(delegate, "Delegate address copied")}>
                <ICopy />
              </button>
            )}
          </div>
          <div class="gstats" style={{ gridTemplateColumns: "repeat(3,1fr)" }}>
            <div><small>Fee balance</small><b>—</b></div>
            <div><small>Covers about</small><b>—</b></div>
            <div><small>Signs for</small><b>{plural(active.filter((g) => g.delegate).length, "grant")}</b></div>
          </div>
        </div>
      </div>
    </section>
  );
}

function YourGrants({ g }: { g: Grants }) {
  const [chosenDraft, setDraft] = useState<GrantDraft>(newDraft);
  const kind = g.l2 ? "x402" : chosenDraft.kind;
  const draft = { ...chosenDraft, kind, asset: kind === "x402" ? "USDC" : chosenDraft.asset };
  const [open, setOpen] = useState(() => !!draft.recipient);
  const list = g.grants?.grants ?? [];
  const periodic = list.some((entry) => entry.kind === "periodic" && Date.now() < entry.expiresAt * 1000);
  const [feeCap, setFeeCap] = useState(DEFAULT_FEE_CAP);
  const blocked = !!g.busy || !!g.activeOperation;

  async function submit() {
    if (await g.request(draft)) setOpen(false);
  }

  const tools = !open && (
    <Button sm variant="pri" id="gNew" onClick={() => setOpen(true)}><IPlus />New grant</Button>
  );
  return (
    <section class="gsec" id="gYour">
      <div class="gsec-h">
        <div>
          <h4>Your grants<span class="gcount">{list.length}</span></h4>
          <p>Limits on each card, live state below them. Add a new one with a recipient, token, total and deadline.</p>
        </div>
        {tools}
      </div>
      <div class="gsec-b">
        {open && g.grants && (
          <GrantForm draft={draft} assets={g.grants.supportedAssets} error={g.error} busy={g.busy === "request"} l2={g.l2}
            disabled={!draftComplete(draft) || blocked || (draft.kind === "x402" && !g.grants.supportedAssets.includes("USDC"))}
            onChange={(patch) => setDraft((d) => ({ ...d, ...patch }))} onCancel={() => setOpen(false)} onSubmit={() => void submit()} />
        )}
        {!open && g.error && <div class="gerr" role="alert">{g.error}</div>}
        {g.status && <p class="gexp" role="status">{g.status}</p>}
        <div id="glist" role="list" aria-label="Verified grants">
          {list.length ? [...list].sort((a, b) => Number(isActive(b)) - Number(isActive(a))).map((entry) => (
            <GrantCard key={entry.id} grant={entry} revoking={g.busy === "revoke:" + entry.id} disabled={blocked} onRevoke={() => void g.revoke(entry.id)} />
          )) : (
            <div class="gcard" style={{ color: "var(--muted)", fontSize: "14px" }}>
              No verified grants for this account on the active network. Use <b style={{ fontWeight: 500, color: "var(--text)" }}>New grant</b> to add one.
            </div>
          )}
        </div>
        {g.grants?.recordId && <GrantRecord operationId={g.grants.recordId} label="Record of the grant check" />}
        {periodic && <DueForm feeCap={feeCap} busy={g.busy === "pay"} disabled={!!g.busy} onFeeCap={setFeeCap} onPay={() => void g.payDue(feeCap)} />}
        {g.payments && <DueSummary result={g.payments} />}
        {g.x402Consents.length > 0 && <div class="gcard">
          <p class="gexp">Services allowed to charge without asking</p>
          <ul>{g.x402Consents.map((consent) => <li key={consent.id}>
            <p>{consent.destination} ({consent.kind})</p>
            <p class="field-help">Payee {consent.payTo}, facilitators {consent.facilitator.split(",").join(", ")}</p>
            <Button sm disabled={!!g.busy} onClick={() => void g.removeConsent(consent.id)}>Remove approval</Button>
          </li>)}</ul>
        </div>}
        {g.x402Payments.length > 0 && <X402Summary payments={g.x402Payments} />}
      </div>
    </section>
  );
}

function GrantsBody({ g }: { g: Grants }) {
  if (g.loadError && !g.grants) {
    return (
      <div class="gcard">
        <p class="gerr" role="alert">{g.loadError}</p>
        <Button sm onClick={g.reload}>Refresh</Button>
      </div>
    );
  }
  if (!g.grants) return <div class="gcard" aria-busy="true">Loading grants…</div>;
  const list = g.grants.grants;
  return (
    <>
      <KeyStrip list={list} />
      {g.loadError && <p class="gerr" role="alert">{g.loadError}</p>}
      <div class="gp-two">
        <WaitingSection g={g} />
        <DelegateSection list={list} />
      </div>
      <YourGrants g={g} />
    </>
  );
}

// The Grants screen (reference #apPage): key figures, waiting requests, the delegate key, your grants, then token allowances and the private wallet.
export function GrantsPage() {
  const wallet = useStore(store, (s) => s.wallet);
  const activeRPC = useStore(store, (s) => s.settings?.activeRpcId);
  const canManage = wallet?.source === "bridge" && !!activeRPC;
  useEffect(() => {
    if (!canManage) requestGrantDraft("");
  }, [canManage]);
  const scope = `${wallet?.address}|${wallet?.reportedChainId}|${activeRPC}`;
  return (
    <div class="scroller">
      <div class="page" id="apPage">
        <TitleInfo title="Grants">
          Approve a grant's terms once in your browser wallet. After that, Verity's delegate key pays within those limits and covers network fees from its own ETH. Anything outside them comes back to you for review.
        </TitleInfo>
        {canManage ? (
          <GrantsLoaded key={scope} />
        ) : (
          <div class="gcard" style={{ marginTop: "28px", color: "var(--muted)", fontSize: "14px" }}>
            Connect a browser wallet and activate an RPC profile to manage grants.
          </div>
        )}
        <AllowancesSection />
      </div>
    </div>
  );
}

function GrantsLoaded() {
  const g = useGrants();
  return <section aria-label="Grants"><GrantsBody g={g} /></section>;
}
