import { VenueHolds } from "./ContractWatcherView";
import { BrowserPicker } from "./SettingsParts";
import { DefaultAssetSetting } from "../verity/DefaultAsset";
import { BrowserHeading } from "../verity/SettingsSections";
import { RecordToggle } from "./ActionRecordView";
import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import {
  desktopAPI,
  type AccountSafetyView,
  type BalanceResult,
  type WalletOperationInfo,
  type WalletResultNotice,
  type WalletStateView,
} from "../bridge/api";
import { useStore } from "../lib/store";
import { ANVIL, SEPOLIA, chainName, countdown, isSupportedChain, relativeTime, supportedChains } from "../lib/format";
import { walletErrorText } from "../lib/codes";
import { describeThrown, errorCode, type ErrorCopy } from "../lib/errors";
import { useNow } from "../lib/hooks";
import { openSettings, refreshSettings, refreshWallet, store, toast, walletConnected } from "../state/app";
import { Badge, Button, Skeleton, TextField } from "../ui/controls";
import { Banner, InlineConfirm } from "../ui/feedback";
import { IconShield, IconWallet } from "../ui/icons";
import { WalletBanner } from "../verity/WalletBanner";

// "16m" reads as a duration on its own, so a recent time says how long ago it was.
function agoText(t: string): string {
  return t === "Now" ? "Just now" : /^\d+m$/.test(t) ? `${t} ago` : t;
}

// Operations the user canceled here, so their disappearance is not reported as unexplained.
const canceledOps = new Set<string>();

const operationNames = {
  connect: "connection",
  switch: "network switch",
  sign_tx: "transaction signature",
  send_batch: "batch payment",
  request_grant: "spending permission",
  sign_call: "contract call",
  send_calls: "batch of contract calls",
  disable_grant: "grant revoke",
  railgun: "private wallet operation",
} as const;

export function WalletView() {
  const wallet = useStore(store, (s) => s.wallet);
  const activeRpcId = useStore(store, (s) => s.settings?.activeRpcId ?? "");
  const outcome = useStore(store, (s) => s.walletOutcome);
  const [forgetGuidance, setForgetGuidance] = useState<string | null>(null);
  const [revealed, setRevealed] = useState(false);
  useEffect(() => setRevealed(false), [wallet?.address, wallet?.reportedChainId, activeRpcId]);
  const [ended, clearEnded] = useOperationEnded(wallet, outcome, (op, w) =>
    toast(op.kind === "connect" ? "Wallet connected." : `Wallet reports ${chainName(w.reportedChainId)}.`)
  );

  useEffect(() => {
    void refreshWallet();
  }, []);

  if (!wallet) {
    return (
      <div class="page">
        <header class="page-header">
          <h1 class="page-title">Wallet</h1>
        </header>
        <div class="page-body" aria-busy="true">
          <div class="card card-pad">
            <Skeleton lines={3} />
          </div>
        </div>
      </div>
    );
  }

  return (
    <div class="scroller"><div class={`page${revealed ? " reveal" : ""}`} id="wlPage">
      <h1 class="ph1">Wallet</h1>
      <WalletBanner wallet={wallet} revealed={revealed} onReveal={() => setRevealed((v) => !v)}>
        <BalanceSlot key={`${wallet.address}|${wallet.reportedChainId}|${activeRpcId}`} wallet={wallet} masked={!revealed} />
      </WalletBanner>
      <div class="page-body">
        {!wallet.bridgeAvailable && (
          <Banner tone="warning" title="Wallet connection unavailable">
            {wallet.bridgeUnavailableNote ?? "The local wallet connection could not start. Chat and watching an address still work."}
          </Banner>
        )}
        <OutcomeBanner />
        {ended && !outcome && (
          <Banner
            tone="info"
            title="The wallet request ended without a result"
            actions={
              <Button size="sm" variant="quiet" onClick={clearEnded}>
                Dismiss
              </Button>
            }
          >
            The browser page closed, the request expired, or the wallet declined it.
          </Banner>
        )}
        {forgetGuidance && (
          <Banner
            tone="info"
            title="Wallet forgotten on this Mac"
            actions={
              <Button size="sm" variant="quiet" onClick={() => setForgetGuidance(null)}>
                Dismiss
              </Button>
            }
          >
            {forgetGuidance}
          </Banner>
        )}
        {wallet.activeOperation && <OperationPanel op={wallet.activeOperation} />}

        <VenueHolds />

        <section class="group" aria-labelledby="w-account">
          <h2 class="group-title" id="w-account">
            Account
          </h2>
          <div class="card card-pad">
            <AccountSummary wallet={wallet} onForgotten={setForgetGuidance} />
          </div>
        </section>

        <section class="group" aria-labelledby="w-safety">
          <h2 class="group-title" id="w-safety">
            Account safety
          </h2>
          <div class="card card-pad">
            <AccountSafetySlot wallet={wallet} />
          </div>
        </section>

        <section class="group" aria-labelledby="set-browser">
          <BrowserHeading />
          <div class="card card-pad">
            <BrowserPicker />
          </div>
        </section>

        <section class="group" aria-labelledby="w-asset">
          <h2 class="group-title" id="w-asset">Payments</h2>
          <div class="card card-pad">
            <DefaultAssetSetting />
          </div>
        </section>

        {/* A saved watch address would replace the connected wallet in the one wallet row (spec 5.9). */}
        {!walletConnected(wallet) && (
          <section class="group" aria-labelledby="w-watch">
            <h2 class="group-title" id="w-watch">
              Watch an address
            </h2>
            <div class="card card-pad">
              <WatchOnlyForm />
            </div>
          </section>
        )}
      </div>
    </div></div>
  );
}

function AccountSummary({
  wallet,
  onForgotten,
}: {
  wallet: WalletStateView;
  onForgotten: (guidance: string) => void;
}) {
  const [confirmForget, setConfirmForget] = useState(false);
  const [busy, setBusy] = useState(false);

  if (!wallet.connected || !wallet.address) {
    return (
      <div class="account-empty">
        <span class="account-empty-icon" aria-hidden="true">
          <IconWallet size={20} />
        </span>
        <div>
          <p class="account-empty-title">No wallet connected</p>
          <p class="field-help">
            Connect opens a local page in your browser. Your wallet extension asks you to share an address.
          </p>
        </div>
        <ConnectButton wallet={wallet} primary />
      </div>
    );
  }

  const chainId = wallet.reportedChainId;
  const wrongChain = wallet.source === "bridge" && chainId !== undefined && !isSupportedChain(chainId);

  async function forget(): Promise<void> {
    setBusy(true);
    try {
      const res = await desktopAPI.forgetWallet();
      await refreshWallet();
      onForgotten(res.extensionGuidance);
    } catch (err) {
      toast(describeThrown(err).title, "error");
    } finally {
      setBusy(false);
      setConfirmForget(false);
    }
  }

  return (
    <div class="account">
      <div class="account-head">
        <p class="account-label">
          {wallet.source === "watch_only" ? "Watch-only address" : "Address reported by your browser wallet"}
        </p>
      </div>
      <p class="address mono" aria-label={`Address ${wallet.address.split("").join(" ")}`}>
        {wallet.address}
      </p>
      <dl class="facts">
        <div>
          <dt>Source</dt>
          <dd>{wallet.source === "watch_only" ? "Typed in this app" : "Browser wallet"}</dd>
        </div>
        <div>
          <dt>Network</dt>
          <dd>
            {wallet.source === "watch_only"
              ? "Not reported for watch-only addresses"
              : `${chainName(chainId, wallet.reportedChainName)}${chainId !== undefined ? ` (${chainId})` : ""}`}
            {wrongChain && (
              <>
                {" "}
                <Badge tone="danger">Unsupported</Badge>
              </>
            )}
          </dd>
        </div>
        {wallet.updatedAtMs !== undefined && (
          <div>
            <dt>Updated</dt>
            <dd>{agoText(relativeTime(wallet.updatedAtMs))}</dd>
          </div>
        )}
      </dl>

      {wrongChain && (
        <Banner tone="warning" title={`Your wallet is on ${chainName(chainId, wallet.reportedChainName)}`}>
          Verity works with Sepolia and Anvil only. Switch the wallet to one of them. The wallet asks you
          to approve the change.
        </Banner>
      )}

      <div class="account-actions">
        <ConnectButton wallet={wallet} label={wallet.source === "bridge" ? "Reconnect" : "Connect wallet"} />
        {wallet.source === "bridge" &&
          supportedChains
            .filter((c) => c.id !== chainId)
            .map((c) => (
              <SwitchButton
                key={c.id}
                chainId={c.id}
                label={`Switch to ${c.name}`}
                wallet={wallet}
                primary={wrongChain && c.id === SEPOLIA}
              />
            ))}
        <span class="spacer" />
        {!confirmForget && (
          <Button variant="destructive-quiet" size="sm" onClick={() => setConfirmForget(true)}>
            Forget wallet
          </Button>
        )}
      </div>
      {confirmForget && (
        <InlineConfirm
          destructive
          message="Forget this wallet?"
          detail="Verity deletes the saved address from this Mac. Your wallet extension keeps its own record of this site until you disconnect it there."
          confirmLabel="Forget"
          busy={busy}
          onCancel={() => setConfirmForget(false)}
          onConfirm={() => void forget()}
        />
      )}
    </div>
  );
}

// Runs one wallet bridge request with a busy flag and its error, then reloads the wallet.
export function useWalletAction(): [boolean, ErrorCopy | null, (fn: () => Promise<unknown>) => Promise<void>] {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ErrorCopy | null>(null);
  async function run(fn: () => Promise<unknown>): Promise<void> {
    setBusy(true);
    setError(null);
    store.set({ walletOutcome: null });
    try {
      await fn();
      await refreshWallet();
    } catch (err) {
      setError(describeThrown(err));
    } finally {
      setBusy(false);
    }
  }
  return [busy, error, run];
}

export function ConnectButton({
  wallet,
  primary = false,
  label = "Connect wallet",
}: {
  wallet: WalletStateView;
  primary?: boolean;
  label?: string;
}) {
  const [busy, error, run] = useWalletAction();
  return (
    <div class="action-with-error">
      <Button
        variant={primary ? "primary" : "secondary"}
        size="sm"
        busy={busy}
        disabled={!wallet.bridgeAvailable || !!wallet.activeOperation}
        onClick={() => void run(() => desktopAPI.connectWallet())}
      >
        {label}
      </Button>
      {error && <ActionError copy={error} />}
    </div>
  );
}

function SwitchButton({
  chainId,
  label,
  wallet,
  primary,
}: {
  chainId: number;
  label: string;
  wallet: WalletStateView;
  primary: boolean;
}) {
  const [busy, error, run] = useWalletAction();
  return (
    <div class="action-with-error">
      <Button
        size="sm"
        variant={primary ? "primary" : "secondary"}
        busy={busy}
        disabled={!wallet.bridgeAvailable || !!wallet.activeOperation}
        onClick={() => void run(() => desktopAPI.switchWalletNetwork({ chainId }))}
      >
        {label}
      </Button>
      {error && <ActionError copy={error} />}
    </div>
  );
}

function ActionError({ copy }: { copy: ErrorCopy }) {
  return (
    <p class="field-error" role="alert">
      {copy.title} {copy.detail}
      {copy.action === "settings" && (
        <>
          {" "}
          <button type="button" class="text-link" onClick={() => openSettings(copy.section)}>
            Open Settings
          </button>
        </>
      )}
    </p>
  );
}

// Watches the open wallet request: it returns the request that ended with no result, no cancel and no success,
// and calls onSucceeded for a connect or switch that changed the wallet.
export function useOperationEnded(
  wallet: WalletStateView | null,
  outcome: WalletResultNotice | null,
  onSucceeded?: (op: WalletOperationInfo, wallet: WalletStateView) => void
): [WalletOperationInfo | null, () => void] {
  const [ended, setEnded] = useState<WalletOperationInfo | null>(null);
  const lastOp = useRef<{ op: WalletOperationInfo; updatedAtMs: number | undefined } | null>(null);
  useEffect(() => {
    const prev = lastOp.current;
    const op = wallet?.activeOperation;
    if (op) {
      lastOp.current = { op, updatedAtMs: wallet?.updatedAtMs };
      setEnded(null);
      return;
    }
    if (prev && wallet) {
      lastOp.current = null;
      const succeeded = wallet.connected && wallet.updatedAtMs !== prev.updatedAtMs;
      if (succeeded && (prev.op.kind === "connect" || prev.op.kind === "switch")) {
        onSucceeded?.(prev.op, wallet);
      } else if (!canceledOps.has(prev.op.operationId) && !outcome) {
        setEnded(prev.op);
      }
    }
  }, [wallet?.activeOperation?.operationId, wallet?.updatedAtMs]);
  return [ended, () => setEnded(null)];
}

// Go emits wallet.updated only on success, so this reloads the wallet while the browser page is open and once at expiry.
export function useOperationRefresh(op: WalletOperationInfo | undefined, now: number): void {
  const id = op?.operationId;
  const expired = !!op && op.expiresAtMs <= now;
  useEffect(() => {
    if (!id) {
      return;
    }
    const t = window.setInterval(() => void refreshWallet(), 2000);
    return () => window.clearInterval(t);
  }, [id]);
  useEffect(() => {
    if (expired) {
      void refreshWallet();
    }
  }, [expired]);
}

// Cancels the open wallet request, so its disappearance is not reported as unexplained.
export async function cancelOperation(op: WalletOperationInfo): Promise<void> {
  canceledOps.add(op.operationId);
  try {
    await desktopAPI.cancelWalletOperation();
    await refreshWallet();
    toast("Wallet request canceled. The browser page can no longer report a result.");
  } catch (err) {
    toast(describeThrown(err).title, "error");
  }
}

export function OperationPanel({ op }: { op: WalletOperationInfo }) {
  const now = useNow(true);
  const [canceling, setCanceling] = useState(false);
  useOperationRefresh(op, now);

  async function cancel(): Promise<void> {
    setCanceling(true);
    await cancelOperation(op);
    setCanceling(false);
  }

  const target = op.targetChainId !== undefined ? chainName(op.targetChainId) : "";
  const title = op.kind === "switch" ? `Switching to ${target} in your browser` : `Confirm the ${operationNames[op.kind]} in your browser`;
  const code = op.matchingCode;
  return (
    <section class="operation" aria-labelledby="op-title" aria-live="polite">
      <div class="operation-text">
        <p class="operation-eyebrow">
          <span class="live-dot" aria-hidden="true" />
          Waiting for your wallet
        </p>
        <h2 class="operation-title" id="op-title">
          {title}
        </h2>
        <p class="field-help">
          Check that the page in your browser shows this same code before you approve anything in the wallet.
          If the codes differ, cancel.
        </p>
      </div>
      <div class="operation-code-wrap">
        <p class="operation-code mono" aria-label={`Matching code ${code.split("").join(" ")}`}>
          {code.split("").map((ch, i) => (
            <span key={i} class={ch === "-" || ch === " " ? "code-sep" : "code-char"}>
              {ch}
            </span>
          ))}
        </p>
        <p class="operation-expiry">Expires in {countdown(op.expiresAtMs, now)}</p>
      </div>
      <div class="operation-actions">
        <Button size="sm" busy={canceling} onClick={() => void cancel()}>
          Cancel request
        </Button>
      </div>
    </section>
  );
}

function OutcomeBanner() {
  const outcome = useStore(store, (s) => s.walletOutcome);
  if (!outcome || outcome.status === "ok") {
    return null;
  }
  const dismiss = (
    <Button size="sm" variant="quiet" onClick={() => store.set({ walletOutcome: null })}>
      Dismiss
    </Button>
  );
  return <OutcomeCopy outcome={outcome} actions={dismiss} />;
}

// The one-line title of a wallet request that did not succeed.
export function outcomeTitle(outcome: WalletResultNotice): string {
  const target = outcome.targetChainId;
  const walletName = outcome.providerName ?? "The wallet";
  switch (outcome.status) {
    case "rejected":
      return `${walletName} declined the ${operationNames[outcome.kind]}`;
    case "unrecognized_chain":
      return `Your wallet does not know ${chainName(target)} yet`;
    case "atomic_unsupported":
      return outcome.kind === "send_calls" ? "Your wallet cannot send these together" : "This wallet cannot send an atomic batch";
    case "no_provider":
      return "No wallet extension found in that browser";
  }
  if (outcome.kind !== "connect" && outcome.kind !== "switch") {
    return `The ${operationNames[outcome.kind]} request failed`;
  }
  switch (outcome.errorCode) {
    case "wallet_save_failed":
      return `${walletName} answered, but Verity could not save it`;
    case "invalid_wallet_response":
      return `${walletName} reported an address or network Verity refused`;
    case "chain_mismatch":
      return `${walletName} did not switch to ${chainName(target)}`;
  }
  return "The browser page reported an error";
}

function OutcomeCopy({ outcome, actions }: { outcome: WalletResultNotice; actions: ComponentChildren }) {
  const target = outcome.targetChainId;
  const title = outcomeTitle(outcome);
  switch (outcome.status) {
    case "rejected":
      return (
        <Banner
          tone="warning"
          title={title}
          actions={actions}
          live
        >
          Nothing changed in Verity. Try again when you are ready to approve it in the wallet.
        </Banner>
      );
    case "unrecognized_chain":
      return (
        <Banner tone="warning" title={title} actions={actions} live>
          <p>Add the network in the wallet manually, then choose Switch again. Verity does not add networks for you.</p>
          <dl class="facts facts-compact">
            <div>
              <dt>Network name</dt>
              <dd>{chainName(target)}</dd>
            </div>
            <div>
              <dt>Chain ID</dt>
              <dd class="mono">{target ?? ""}</dd>
            </div>
            <div>
              <dt>Currency</dt>
              <dd class="mono">{target === SEPOLIA ? "SepoliaETH" : "ETH"}</dd>
            </div>
            <div>
              <dt>RPC URL</dt>
              <dd>
                {target === ANVIL
                  ? "Your Anvil loopback node (for example http://127.0.0.1:8545). Point Verity and your wallet at the same local node: chain ID 31337 alone cannot tell local nodes apart."
                  : "A Sepolia RPC endpoint you trust"}
              </dd>
            </div>
          </dl>
        </Banner>
      );
    case "atomic_unsupported":
      // For typed calls, Go offers to send them one at a time (sequenceFallbackText in
      // internal/app/call_actions.go), so the banner says the same.
      if (outcome.kind === "send_calls") {
        return (
          <Banner tone="warning" title={title} actions={actions} live>
            They will go one at a time. If one fails, the ones before it stay done. Verity asks you before the first one opens.
          </Banner>
        );
      }
      return (
        <Banner tone="warning" title={title} actions={actions} live>
          Choose a wallet that supports atomic batch payments.
        </Banner>
      );
    case "no_provider":
      return (
        <Banner tone="warning" title={title} actions={actions} live>
          Install or enable a wallet extension there, or pick another browser in Settings.
        </Banner>
      );
    default:
      if (outcome.kind !== "connect" && outcome.kind !== "switch") {
        return (
          <Banner tone="error" title={title} actions={actions} live>
            <p>{walletErrorText(outcome.errorCode)}</p>
            Check the recorded status below before starting another request.
          </Banner>
        );
      }
      if (outcome.errorCode === "wallet_save_failed") {
        return (
          <Banner tone="error" title={title} actions={actions} live>
            Nothing was changed. Try again; if it keeps failing, quit and reopen Verity.
          </Banner>
        );
      }
      if (outcome.errorCode === "invalid_wallet_response") {
        return (
          <Banner tone="error" title={title} actions={actions} live>
            The response was malformed or named an unsupported network, so nothing was saved. If you picked a
            different wallet in the browser than you meant to, try again and choose the right one.
          </Banner>
        );
      }
      if (outcome.errorCode === "chain_mismatch") {
        return (
          <Banner tone="warning" title={title} actions={actions} live>
            The wallet still reports another network after the request. Switch it in the wallet, or try again.
          </Banner>
        );
      }
      return (
        <Banner tone="error" title={title} actions={actions} live>
          {outcome.errorCode ? `Code: ${outcome.errorCode}. ` : ""}Nothing changed. Try again.
        </Banner>
      );
  }
}

// shortEth cuts an exact decimal string to at most `places` fraction digits without rounding,
// so the short form never claims more than the RPC reported.
function shortEth(exact: string, places = 6): { short: string; cut: boolean } {
  const dot = exact.indexOf(".");
  if (dot < 0 || exact.length - dot - 1 <= places) {
    return { short: exact, cut: false };
  }
  const short = exact.slice(0, dot + 1 + places).replace(/\.?0+$/, "");
  // A nonzero amount must never read as 0.
  if (/^0?$/.test(short) && /[1-9]/.test(exact)) {
    return { short: `<0.${"0".repeat(places - 1)}1`, cut: true };
  }
  return { short, cut: true };
}

// AccountSafetySlot shows the account's EIP-7702 delegation, read through the active RPC.
function AccountSafetySlot({ wallet }: { wallet: WalletStateView }) {
  // key is the account, network and RPC profile that a result belongs to, so a result
  // never shows for another account while that account's read runs.
  const [state, setState] = useState<{ key: string; view: AccountSafetyView | null; error: ErrorCopy | null } | null>(null);
  const activeRpcId = useStore(store, (s) => s.settings?.activeRpcId ?? "");
  const [readSeq, setReadSeq] = useState(0);
  const [busy, setBusy] = useState(false);
  const sourceKey = `${wallet.address ?? ""}|${wallet.reportedChainId ?? ""}|${activeRpcId}`;

  useEffect(() => {
    if (!wallet.address) {
      setState(null);
      return;
    }
    let live = true;
    setBusy(true);
    desktopAPI
      .getAccountSafety()
      .then((view) => live && setState({ key: sourceKey, view, error: null }))
      .catch((err: unknown) => live && setState({ key: sourceKey, view: null, error: describeThrown(err, { kind: "rpc" }) }))
      .finally(() => live && setBusy(false));
    return () => {
      live = false;
    };
  }, [sourceKey, readSeq]);

  if (!wallet.address) {
    return <p class="balance-empty">Connect a wallet or watch an address to check what can act for it.</p>;
  }
  const refresh = (
    <Button size="sm" variant="quiet" busy={busy} onClick={() => setReadSeq((n) => n + 1)}>
      Check again
    </Button>
  );
  if (!state || state.key !== sourceKey) {
    return (
      <div aria-busy="true" aria-label="Checking the account">
        <Skeleton width="short" />
      </div>
    );
  }
  if (state.error || !state.view) {
    return (
      <div>
        <p class="field-help">{state.error?.title ?? "The account could not be checked."}</p>
        {refresh}
      </div>
    );
  }
  const v = state.view;
  return (
    <div>
      {v.delegate && !v.delegateKnown && (
        <Banner tone="warning" title="Unknown delegation">
          This account is delegated to <span class="mono">{v.delegate}</span>. That contract can act for the account. If you did
          not set this delegation, remove it in your wallet.
        </Banner>
      )}
      {v.delegate && v.delegateKnown && (
        <p>
          Delegated to the {v.delegateName ?? "framework delegator"} at <span class="mono">{v.delegate}</span>. Spending permissions
          that you grant use it.
        </p>
      )}
      {!v.delegate && v.contractCode && <p>This account is a contract account.</p>}
      {!v.delegate && !v.contractCode && <p>No delegation. Only your wallet can act for this account.</p>}
      <p class="field-help">
        Checked at block {v.checkedAtBlock} on {chainName(v.chainId)}. {refresh}
      </p>
      {v.recordId && <RecordToggle key={v.recordId} scope={v.recordId} />}
    </div>
  );
}

export function BalanceSlot({ wallet, masked = false }: { wallet: WalletStateView; masked?: boolean }) {
  const [state, setState] = useState<{ balance: BalanceResult | null; error: ErrorCopy | null; code: string } | null>(null);
  const activeRpcId = useStore(store, (s) => s.settings?.activeRpcId ?? "");
  const [readSeq, setReadSeq] = useState(0);
  const [refreshing, setRefreshing] = useState(false);
  const sourceKey = `${wallet.address ?? ""}|${wallet.reportedChainId ?? ""}|${activeRpcId}`;
  const lastSourceKey = useRef(sourceKey);

  useEffect(() => {
    if (!wallet.address) {
      setState(null);
      return;
    }
    let live = true;
    // A new address or RPC clears the old figure; a refresh keeps it until the new one arrives.
    if (lastSourceKey.current !== sourceKey) {
      lastSourceKey.current = sourceKey;
      setState(null);
    }
    setRefreshing(true);
    desktopAPI
      .readBalance({})
      .then((r) => live && setState({ balance: r.balance, error: null, code: "" }))
      .catch((err: unknown) => {
        const code = errorCode(err);
        if (code.startsWith("keychain_")) {
          void refreshSettings();
        }
        if (live) {
          setState({ balance: null, error: describeThrown(err, { kind: "rpc" }), code });
        }
      })
      .finally(() => live && setRefreshing(false));
    return () => {
      live = false;
    };
  }, [sourceKey, readSeq]);

  const refresh = (
    <Button size="sm" variant="quiet" busy={refreshing} onClick={() => setReadSeq((n) => n + 1)}>
      Refresh
    </Button>
  );

  if (!wallet.address) {
    return <p class="balance-empty">Connect a wallet or watch an address to see its balance here.</p>;
  }
  if (!state) {
    return (
      <div aria-busy="true" aria-label="Reading balance">
        <Skeleton width="short" />
      </div>
    );
  }
  if (state.balance) {
    const b = state.balance;
    const age =
      b.headerAgeSec < 60
        ? `${b.headerAgeSec}s old`
        : b.headerAgeSec < 3600
          ? `${Math.floor(b.headerAgeSec / 60)}m old`
          : `${Math.floor(b.headerAgeSec / 3600)}h old`;
    const amount = shortEth(b.formattedEth);
    return (
      <div class="balance">
        <div class="balance-head">
          <p class="balance-amount" title={masked ? "Balance hidden" : `${b.formattedEth} ETH`}>
            <span class="mono">{masked ? "•••• ••••" : amount.short}</span> <span class="balance-unit">ETH</span>
          </p>
          {refresh}
        </div>
        {amount.cut && !masked && (
          <p class="field-help">
            Exact: <span class="mono">{b.formattedEth}</span> ETH
          </p>
        )}
        <p class="field-help">
          Reported by your RPC{b.profileLabel && b.profileLabel !== chainName(b.chainId) ? ` ${b.profileLabel}` : ""},{" "}
          <span class="mono">{b.safeOrigin}</span> on {chainName(b.chainId)}, at block {b.blockNumber.toLocaleString()}{" "}
          ({age}).
        </p>
      </div>
    );
  }
  return (
    <div class="balance-pending">
      <div class="balance-head">
        <p class="balance-error">{state.error?.title}</p>
        {refresh}
      </div>
      {state.error?.detail && <p class="field-help">{state.error.detail}</p>}
      {state.error?.action === "settings" && (
        <Button size="sm" onClick={() => openSettings(state.error?.section)}>
          Open Settings
        </Button>
      )}
    </div>
  );
}

export function WatchOnlyForm({ onSaved }: { onSaved?: () => void }) {
  const [value, setValue] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<string | null>(null);

  async function save(): Promise<void> {
    if (!value.trim()) {
      return;
    }
    setBusy(true);
    setError(null);
    setResult(null);
    try {
      const res = await desktopAPI.setWatchAddress({ address: value.trim() });
      store.set({ wallet: res.wallet });
      const saved = res.wallet.address ?? "";
      setResult(
        saved !== value.trim()
          ? `Watching ${saved}. Shown in its EIP-55 checksum form.`
          : `Watching ${saved}.`
      );
      setValue("");
      onSaved?.();
    } catch (err) {
      const copy = describeThrown(err);
      setError(copy.detail ? `${copy.title} ${copy.detail}` : copy.title);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div class="watch-form">
      <div class="watch-input">
        <TextField
          label="Ethereum address"
          mono
          value={value}
          placeholder="0x…"
          maxLength={64}
          error={error}
          help="Replaces any connected wallet."
          onInput={(v) => {
            setValue(v);
            setError(null);
          }}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              e.preventDefault();
              void save();
            }
          }}
        />
      </div>
      <Button busy={busy} disabled={!value.trim()} onClick={() => void save()}>
        Watch
      </Button>
      {result && (
        <p class="field-help watch-result" role="status">
          {result}
        </p>
      )}
    </div>
  );
}
