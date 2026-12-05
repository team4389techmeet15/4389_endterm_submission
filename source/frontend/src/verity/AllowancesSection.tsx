import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, subscribeAppNotices, type AllowanceList, type AllowanceView } from "../bridge/api";
import { useStore } from "../lib/store";
import {
  callFailed,
  callLanded,
  clearPausedSequence,
  markLeftoverRevoking,
  markPausedRevoking,
  refreshWallet,
  revokeFailureText,
  store,
  type LeftoverEntry,
  type PausedEntry,
} from "../state/app";
import { Badge, Button } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { RecordToggle } from "../views/ActionRecordView";
import { rpcErrorText } from "./rpcError";

// AllowancesSection lists who can spend the account's tokens and revokes one allowance to
// zero. A check reads the chain, so it runs only when the user asks.
export function AllowancesSection() {
  const wallet = useStore(store, (s) => s.wallet);
  const activeRPC = useStore(store, (s) => s.settings?.activeRpcId);
  const scope = `${wallet?.address}|${wallet?.reportedChainId}|${activeRPC}`;
  return (
    <section class="gsec" aria-labelledby="allowances-title">
      <div class="gsec-h">
        <div>
          <h4 id="allowances-title">Who can spend your tokens</h4>
          <p>Contracts and accounts that an approval lets move your tokens. Revoke sets one allowance to zero.</p>
        </div>
      </div>
      <div class="gsec-b">
        <PausedSequences canRevoke={wallet?.source === "bridge"} />
        <LeftoverAllowances canRevoke={wallet?.source === "bridge"} />
        <div class="gcard">
          {wallet?.address && activeRPC ? (
            <AllowanceControls key={scope} canRevoke={wallet.source === "bridge"} />
          ) : (
            <p class="field-help">Connect a wallet or watch an address, and activate an RPC profile, to check its allowances.</p>
          )}
        </div>
      </div>
    </section>
  );
}

function AllowanceControls({ canRevoke }: { canRevoke: boolean }) {
  const activeOperation = useStore(store, (s) => s.wallet?.activeOperation);
  const [list, setList] = useState<AllowanceList | null>(null);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  const listRef = useRef(list);
  listRef.current = list;

  async function check() {
    setBusy("check");
    setError("");
    try {
      setList(await desktopAPI.listAllowances());
    } catch (err) {
      setError(rpcErrorText(err));
    } finally {
      setBusy("");
    }
  }

  // Go posts call.status_updated as a revoke of a shown row moves. The row leaves the list
  // once the revoke is on chain, and offers Revoke again when the revoke ended without
  // effect, with no new read of the chain.
  useEffect(() => subscribeAppNotices((n) => {
    if (n.kind !== "call.status_updated") {
      return;
    }
    const call = n.payload;
    const row = listRef.current?.allowances.find((a) => a.revokeActionId === call.id);
    if (!row) {
      return;
    }
    const spender = row.spenderName || row.spender;
    if (callLanded(call.state)) {
      setList((cur) => cur && { ...cur, allowances: cur.allowances.filter((a) => a.revokeActionId !== call.id) });
      setError("");
      setStatus(`Revoked. ${spender} can no longer spend your ${row.token}.`);
      return;
    }
    const pending = !callFailed(call.state);
    if (row.revokePending === pending) {
      return;
    }
    setList((cur) => cur && {
      ...cur,
      allowances: cur.allowances.map((a) => (a.revokeActionId === call.id ? { ...a, revokePending: pending } : a)),
    });
    if (!pending) {
      setStatus("");
      setError(`${revokeFailureText(call.state)} ${spender} can still spend your ${row.token}.`);
    }
  }), []);

  async function revoke(row: AllowanceView) {
    const key = row.tokenAddress + row.spender;
    setBusy("revoke:" + key);
    setError("");
    setStatus("");
    try {
      store.set({ walletOutcome: null });
      const result = await desktopAPI.revokeAllowance({ token: row.tokenAddress, spender: row.spender });
      setList((cur) => cur && {
        ...cur,
        allowances: cur.allowances.map((a) => (a === row ? { ...a, revokePending: true, revokeActionId: result.actionId } : a)),
      });
      setStatus("Compare the matching code above with the browser page before approving the revoke.");
      await refreshWallet();
    } catch (err) {
      setError(rpcErrorText(err));
    } finally {
      setBusy("");
    }
  }

  const incomplete = list?.tokens.filter((t) => t.incomplete) ?? [];
  return (
    <div class="row-form">
      {list && (
        list.allowances.length ? (
          <ul aria-label="Allowances">
            {list.allowances.map((row) => {
              const key = row.tokenAddress + row.spender;
              return (
                <li key={key}>
                  <strong>{row.unlimited ? "Unlimited" : row.amount}</strong> {row.token} for{" "}
                  {row.spenderName ? <>{row.spenderName} (<span class="mono" title={row.spender}>{row.spender}</span>)</> : <span class="mono">{row.spender}</span>}
                  {" "}
                  {row.revokePending ? (
                    <Badge tone="warning">Revoke pending</Badge>
                  ) : canRevoke ? (
                    <Button size="sm" busy={busy === "revoke:" + key} disabled={!!busy || !!activeOperation} onClick={() => void revoke(row)}>
                      Revoke
                    </Button>
                  ) : null}
                  {row.revokeActionId && <RecordToggle scope={row.revokeActionId} label="Record of the call" />}
                </li>
              );
            })}
          </ul>
        ) : (
          <p class="field-help">No allowance found for the checked blocks.</p>
        )
      )}
      {incomplete.length > 0 && (
        <Banner tone="info" title="This list may be missing older approvals">
          <ul aria-label="Tokens not fully checked">
            {incomplete.map((t) => (
              <li key={t.token}>
                {t.scannedFromBlock === 0 && t.checkedToBlock !== undefined
                  ? `${t.token}: approvals after block ${t.checkedToBlock} are not checked yet.`
                  : `${t.token}: approvals before block ${t.scannedFromBlock} are not checked yet.`}
              </li>
            ))}
          </ul>
          Check again to scan further back.
        </Banner>
      )}
      {list && !incomplete.length && (
        <p class="field-help">Every listed token was checked back to its first block. Checked at block {list.checkedAtBlock}.</p>
      )}
      {list && incomplete.length > 0 && <p class="field-help">Checked at block {list.checkedAtBlock}.</p>}
      {list?.recordId && <RecordToggle key={list.recordId} scope={list.recordId} />}
      {!canRevoke && list && <p class="field-help">Connect a browser wallet to revoke an allowance.</p>}
      {error && <Banner tone="error" title={error} live />}
      {status && <p class="field-help" role="status">{status}</p>}
      <div class="row-form-actions">
        <Button busy={busy === "check"} disabled={!!busy} onClick={() => void check()}>
          {list ? "Check again" : "Check allowances"}
        </Button>
      </div>
    </div>
  );
}

// LeftoverAllowances shows the allowances that calls sent one at a time left open when
// they stopped. Revoke uses the same RevokeAllowance path as a listed row.
function LeftoverAllowances({ canRevoke }: { canRevoke: boolean }) {
  const leftovers = useStore(store, (s) => s.leftovers);
  const activeOperation = useStore(store, (s) => s.wallet?.activeOperation);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const [status, setStatus] = useState("");
  if (!leftovers.length) {
    return null;
  }

  async function revoke(l: LeftoverEntry) {
    setBusy(l.sequenceId);
    setError("");
    setStatus("");
    try {
      store.set({ walletOutcome: null });
      const result = await desktopAPI.revokeAllowance({ token: l.token, spender: l.spender });
      markLeftoverRevoking(l.sequenceId, result.actionId);
      setStatus("Compare the matching code above with the browser page before approving the revoke.");
      await refreshWallet();
    } catch (err) {
      setError(rpcErrorText(err));
    } finally {
      setBusy("");
    }
  }

  return (
    <div class="gcard">
      <ul aria-label="Allowances left by stopped calls">
        {leftovers.map((l) => (
          <li key={l.sequenceId}>
            {l.spenderName || <span class="mono">{l.spender}</span>} can still spend your {l.tokenSymbol}. The calls stopped before this allowance
            was removed.{" "}
            {l.revokePending ? (
              <Badge tone="warning">Revoke pending</Badge>
            ) : canRevoke ? (
              <Button size="sm" busy={busy === l.sequenceId} disabled={!!busy || !!activeOperation} onClick={() => void revoke(l)}>
                Revoke
              </Button>
            ) : null}
          </li>
        ))}
      </ul>
      {!canRevoke && <p class="field-help">Connect a browser wallet to revoke an allowance.</p>}
      {error && <Banner tone="error" title={error} live />}
      {status && <p class="field-help" role="status">{status}</p>}
    </div>
  );
}

// pauseReasons gives each reason of call.sequence_paused its plain words.
const pauseReasons: Record<string, string> = {
  fees_rose: "The network fee rose since the last check.",
  review_changed: "The chain changed since the last check.",
  bridge_unavailable: "The browser wallet bridge was not available.",
  nonce_busy: "Another payment or call from this account was still on its way.",
  chain_unavailable: "The app could not reach the network.",
  not_now: "You chose Not now.",
};

const stepKinds: Record<string, string> = {
  erc20_approve: "an approval",
  uniswap_v3_exact_in: "a swap",
  uniswap_v3_exact_out: "a swap",
  uniswap_v2_eth_for_tokens: "a swap",
  uniswap_v2_tokens_for_eth: "a swap",
  weth_deposit: "a wrap of ETH",
  weth_withdraw: "an unwrap of WETH",
  aave_supply: "an Aave supply",
  aave_withdraw: "an Aave withdrawal",
  aave_borrow: "an Aave borrow",
  aave_repay: "an Aave repayment",
  lido_submit: "a Lido stake",
  lido_stake_wrap: "a Lido stake",
  wsteth_wrap: "a wrap of stETH",
  rocketpool_deposit: "a Rocket Pool stake",
};

// PausedSequences shows calls sent one at a time whose next call did not open. The user
// reviews it again, which checks it at a fresh block and asks before the wallet opens, or
// cancels the rest. An allowance the calls hold open meanwhile can be revoked here.
function PausedSequences({ canRevoke }: { canRevoke: boolean }) {
  const paused = useStore(store, (s) => s.pausedSequences);
  const activeOperation = useStore(store, (s) => s.wallet?.activeOperation);
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  if (!paused.length) {
    return null;
  }

  async function act(p: PausedEntry, action: "continue" | "cancel" | "revoke") {
    setBusy(action + ":" + p.sequenceId);
    setError("");
    try {
      if (action === "revoke" && p.leftover) {
        store.set({ walletOutcome: null });
        const result = await desktopAPI.revokeAllowance({ token: p.leftover.token, spender: p.leftover.spender });
        markPausedRevoking(p.sequenceId, result.actionId);
        await refreshWallet();
        return;
      }
      if (action === "continue") {
        await desktopAPI.continueCallSequence({ id: p.sequenceId });
      } else {
        await desktopAPI.cancelCallSequence({ id: p.sequenceId });
      }
      clearPausedSequence(p.sequenceId);
    } catch (err) {
      setError(rpcErrorText(err));
    } finally {
      setBusy("");
    }
  }

  return (
    <div class="gcard">
      <ul aria-label="Calls waiting for you">
        {paused.map((p) => (
          <li key={p.sequenceId}>
            <p>
              Call {p.step} of {p.steps}, {stepKinds[p.stepKind] ?? "a call"}, did not open. {pauseReasons[p.reason] ?? "It needs another look."}
            </p>
            {p.leftover && (
              <p>
                {p.leftover.spenderName || <span class="mono">{p.leftover.spender}</span>} can spend your {p.leftover.tokenSymbol} until the
                next call runs.{" "}
                {p.revokePending ? (
                  <Badge tone="warning">Revoke pending</Badge>
                ) : canRevoke ? (
                  <Button size="sm" busy={busy === "revoke:" + p.sequenceId} disabled={!!busy || !!activeOperation} onClick={() => void act(p, "revoke")}>
                    Revoke
                  </Button>
                ) : null}
              </p>
            )}
            <Button size="sm" busy={busy === "continue:" + p.sequenceId} disabled={!!busy || !!activeOperation} onClick={() => void act(p, "continue")}>
              Review again
            </Button>{" "}
            <Button size="sm" busy={busy === "cancel:" + p.sequenceId} disabled={!!busy} onClick={() => void act(p, "cancel")}>
              Cancel the rest
            </Button>
          </li>
        ))}
      </ul>
      {error && <Banner tone="error" title={error} live />}
    </div>
  );
}
