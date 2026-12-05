import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import {
  desktopAPI, subscribeAppNotices, type PaymentList,
  type CallDraftView, type PaymentProposal, type PaymentReview,
} from "../bridge/api";
import { proposalWarningText } from "../lib/codes";
import { describeThrown, errorCode, type ErrorCopy } from "../lib/errors";
import { chainName, formatWeiETH, formatWeiGwei, shortAddress } from "../lib/format";
import { allowanceRefusal, allowanceResultText, refreshCodes, unsentAllowanceText } from "../lib/review";
import { useStore } from "../lib/store";
import { matchesPaymentLink } from "../lib/paymentLink";
import { endedPaymentText, navigate, openSettings, outcomeLabel, refreshWallet, store, toast } from "../state/app";
import { Badge, Button } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { CallReviewCard, ReviewCard } from "./ReviewCard";
import { TokBadge } from "../verity/overview/TokBadge";
import { ReceiptDetails } from "../verity/ReceiptDetails";

// The page's words for the actions of call drafts.
export const actionNames: Record<string, string> = {
  weth_wrap: "Wrap ETH into WETH",
  weth_unwrap: "Unwrap WETH into ETH",
  lido_stake: "Stake ETH with Lido",
  lido_wrap: "Wrap stETH into wstETH",
  lido_unwrap: "Unwrap wstETH into stETH",
  aave_supply: "Supply to Aave",
  aave_withdraw: "Withdraw from Aave",
  aave_borrow: "Borrow from Aave",
  aave_repay: "Repay Aave debt",
  lighter_reduce: "Reduce a Lighter position",
  lighter_cancel_all: "Cancel all Lighter orders",
  lighter_withdraw: "Withdraw from Lighter",
  flash_deploy_receiver: "Deploy your flash receiver",
  flash_arbitrage: "Run a flash arbitrage",
  bridge_deposit: "Bridge ETH to an L2",
  cctp_send: "Send USDC by Circle CCTP",
  lp_mint: "Open a Uniswap liquidity position",
  lp_increase: "Add to a liquidity position",
  lp_decrease: "Remove liquidity",
  lp_collect: "Collect liquidity fees",
  lp_burn: "Close a liquidity position",
  swap: "Swap on Uniswap V3",
};

function canPrepare(proposal: PaymentProposal) {
  return proposal.kind === "admit" && proposal.mode !== "explain";
}

// The calls of a draft, in order. A draft lists its calls; an older reply without them is one call.
function callsOf(draft: PaymentProposal): PaymentProposal[] {
  return draft.calls?.length ? draft.calls : [draft];
}

export function PaymentView({ conversationId, onDraftsChange, onPaymentsChange }: { conversationId?: string; onDraftsChange?: (ids: string[]) => void; onPaymentsChange?: (payments: PaymentList) => void }) {
  const [payments, setPayments] = useState<PaymentList | null>(null);
  const [review, setReview] = useState<PaymentReview | null>(null);
  // Set when the check before the wallet dialog found the review out of date.
  const [stale, setStale] = useState<ErrorCopy | null>(null);
  // The stale review also opens as a pop-up, since the banner sits above the scrolled card.
  const [staleClosed, setStaleClosed] = useState(false);
  useEffect(() => setStaleClosed(false), [stale]);
  const [busy, setBusy] = useState(false);
  const sectionRef = useRef<HTMLElement>(null);
  const [error, setError] = useState<ErrorCopy | null>(null);
  const ended = useStore(store, (s) => s.endedPayments);
  const shortcut = useStore(store, (s) => s.shortcutReview?.conversationId === conversationId ? s.shortcutReview : null);
  const generation = useRef(0);
  const preparing = useRef(false);
  const preparationEpoch = useRef(0);
  const walletBusy = useStore(store, (s) => !!s.wallet?.activeOperation);
  // A call draft is simulated on the active network.
  const activeChain = useStore(store, (s) => s.settings?.rpcs.find((r) => r.isActive)?.chainId);
  const draftsChanged = useRef(onDraftsChange);
  draftsChanged.current = onDraftsChange;
  const paymentsChanged = useRef(onPaymentsChange);
  paymentsChanged.current = onPaymentsChange;

  async function refresh() {
    const seq = ++generation.current;
    try {
      const result = await desktopAPI.listPayments(conversationId ? { conversationId } : {});
      if (seq === generation.current) {
        setPayments(result);
        paymentsChanged.current?.(result);
        setError(null);
        draftsChanged.current?.((result.proposals ?? []).map((p) => p.id));
      }
    } catch (err) {
      if (seq === generation.current) setError(describeThrown(err));
    }
  }

  const ready = (payments?.proposals ?? []).filter(canPrepare);
  const reviewIDs = ready.map((p) => p.id);
  const draftSignature = reviewIDs.join("|");
  const nextDraft = ready[0];

  useLayoutEffect(() => {
    preparationEpoch.current++;
    setReview(null);
    setStale(null);
    setError(null);
  }, [draftSignature]);

  // Opens the combined drafts’ simulated review without requesting a wallet signature.
  useEffect(() => {
    if (!conversationId || !nextDraft || shortcut || review || busy || walletBusy || error || preparing.current) return;
    preparing.current = true;
    const epoch = ++preparationEpoch.current;
    setBusy(true);
    void desktopAPI.preparePayment({ ids: reviewIDs }).catch((err) => {
      // Drafts that cannot share one batch, such as a transfer and a swap, are reviewed one
      // at a time: the first now, the next once this one is approved or discarded.
      if (reviewIDs.length > 1 && errorCode(err) === "invalid_batch") return desktopAPI.preparePayment({ ids: [reviewIDs[0]!] });
      throw err;
    }).then((result) => {
      if (epoch === preparationEpoch.current) setReview(result.review);
    }).catch((err) => {
      if (epoch === preparationEpoch.current) setError(describeThrown(err));
    }).finally(() => { preparing.current = false; setBusy(false); });
  }, [conversationId, draftSignature, shortcut, review, busy, walletBusy, error]);

  // Opening or leaving a review changes the panel's height a lot. Start each state at the
  // top: in WKWebView, leaving a review while the panel was scrolled to its Back button
  // left the panel painted blank with the sticky heading out of place.
  useLayoutEffect(() => {
    sectionRef.current?.scrollTo({ top: 0 });
  }, [review]);

  useEffect(() => {
    void refresh();
    const unsubscribe = subscribeAppNotices((n) => {
      // A sent call draft, such as a bridge, is listed from its call action (Go appendCallPayments).
      if (n.kind === "wallet.result" || n.kind === "grant.payment" || n.kind === "call.status_updated" || ((n.kind === "payment.receipt" || n.kind === "payment.status_updated") && (!conversationId || n.payload.conversationIds.includes(conversationId))) ||
        ((n.kind === "chat.done" || n.kind === "chat.event") && (!conversationId || conversationId === n.payload.conversationId))) void refresh();
    });
    return () => { generation.current++; preparationEpoch.current++; unsubscribe(); };
  }, [conversationId]);

  async function act(action: () => Promise<void>) {
    if (busy) return;
    generation.current++;
    setBusy(true);
    setError(null);
    try {
      await action();
      await refresh();
    } catch (err) {
      setError(describeThrown(err));
    } finally {
      setBusy(false);
    }
  }

  // Prepares only the completed card request's draft, leaving approval to the hold control.
  useEffect(() => {
    if (!shortcut?.complete || busy) return;
    const expected = shortcut;
    store.set({ shortcutReview: null });
    void act(async () => {
      const result = await desktopAPI.listPayments({ conversationId: expected.conversationId });
      setPayments(result);
      paymentsChanged.current?.(result);
      draftsChanged.current?.(result.proposals.map((p) => p.id));
      const drafts = result.proposals.filter((p) => p.kind !== "closed");
      if (!drafts.length) return;
      if (Date.now() >= expected.link.expiresAtMs || drafts.length !== 1 || !canPrepare(drafts[0]!) ||
        drafts[0]!.mode !== "send" || callsOf(drafts[0]!).length !== 1) {
        throw new Error("Review the card request manually: it did not produce one matching transfer.");
      }
      const prepared = await desktopAPI.preparePayment({ ids: [drafts[0]!.id] });
      if (!matchesPaymentLink(prepared.review, expected.link)) {
        throw new Error("The prepared payment differs from the card request. Check the recipient, amount, and network before reviewing manually.");
      }
      setReview(prepared.review);
    });
  }, [shortcut?.complete, shortcut?.link.id, busy]);

  function callText(p: PaymentProposal) {
    return p.swapFor ? `Swap ${p.amount ?? ""} ${p.asset ?? ""} for ${p.swapFor}`
      : [p.amount, p.asset, p.recipient && "to " + (p.name ? `${p.name} (${p.recipient})` : p.recipient)].filter(Boolean).join(" ");
  }

  // A call draft: the action Go simulated, what it sends and receives, and the most its
  // network fee can be. Approve prepares it again and opens the native dialog, then the wallet.
  function callDraftCard(p: PaymentProposal, call: CallDraftView) {
    const verb = actionNames[call.action] ?? call.action.replaceAll("_", " ");
    const approve = () => void act(async () => {
      const { operation } = await desktopAPI.approveDraft({ id: p.id });
      toast(`Check that your wallet shows matching code ${operation.matchingCode}.`);
    });
    // In the chat's panel a call draft takes the transfer card's form (CallReviewCard).
    if (conversationId) {
      return <CallReviewCard key={p.id} title={[p.ref, verb].filter(Boolean).join(" · ")} call={call} chainId={activeChain}
        busy={busy || walletBusy} onApprove={approve} onDiscard={() => void act(async () => { await desktopAPI.discardPayment({ id: p.id }); })} />;
    }
    return (
      <div key={p.id} class="payment-row">
        <p>{[p.ref, verb].filter(Boolean).join(" · ")}</p>
        <p class="field-help">Sends {call.sends.join(", ")}. Receives {call.receives.join(", ")}.</p>
        {call.condition && <p class="field-help">{call.condition}</p>}
        <p class="field-help">{call.calls > 1 ? `${call.calls} wallet calls in one batch with contract ${call.target}.` : `Contract ${call.target}.`} Maximum network fee {formatWeiETH(call.maxFeeWei)}. Simulated at block {call.block}.</p>
        <Button size="sm" variant="primary" disabled={busy || !!review} onClick={approve}>Approve</Button>{" "}
        {conversationId && <Button size="sm" variant="quiet" disabled={busy || !!review} onClick={() => void act(async () => {
          await desktopAPI.discardPayment({ id: p.id });
        })}>Discard draft</Button>}
      </div>
    );
  }

  // One card per draft, keyed by the draft's id, with its calls in order.
  function draftCard(p: PaymentProposal) {
    if (p.kind === "call" && p.call) return callDraftCard(p, p.call);
    const calls = callsOf(p);
    const title = [p.ref, calls.length > 1 ? `${calls.length} transfers` : callText(calls[0]!)].filter(Boolean).join(" · ");
    return (
      <div key={p.id} class="payment-row">
        <p>{title || p.id}</p>
        {calls.length > 1 && <ol class="draft-calls">{calls.map((c, i) => <li key={i}>{callText(c)}</li>)}</ol>}
        <p class="field-help">{[p.kind === "refuse" ? "Refused" : p.kind === "ask" ? "Choice required" : "", p.mode, p.tier, p.code].filter(Boolean).join(" · ")}</p>
        {[...new Set(calls.flatMap((c) => c.warnings ?? []))].map((warning) => <p class="field-help" key={warning}>{proposalWarningText(warning)}</p>)}
        {conversationId && <Button size="sm" variant="quiet" disabled={busy || !!review} onClick={() => void act(async () => {
          await desktopAPI.discardPayment({ id: p.id });
        })}>Discard draft</Button>}
      </div>
    );
  }

  // Refresh simulation: a fresh review of the same drafts, which the user checks again.
  function refreshSimulation(of: PaymentReview) {
    void act(async () => {
      const result = await desktopAPI.requotePayment({ id: of.id });
      setStale(null);
      setReview(result.review);
    });
  }

  const proposals = (payments?.proposals ?? []).filter((p) => p.kind !== "closed");
  const unsent = payments?.allowanceUnsent ?? [];
  if (conversationId && !proposals.length && !unsent.length && !review && !error) return null;
  return (
    <section ref={sectionRef} class={conversationId ? (review ? "chat-payments has-review" : "chat-payments") : "group"}>
      <h2 class="group-title" hidden={!!conversationId || !!review}>Payment activity</h2>
      {error && <p role="alert">
        {error.title}{" "}
        {error.detail && <>{error.detail}{" "}</>}
        {error.action === "settings" && (
          <Button size="sm" variant="quiet" onClick={() => openSettings(error.section)}>Open Settings</Button>
        )}{" "}
        <Button size="sm" disabled={busy} onClick={() => void refresh()}>Reload</Button>
      </p>}
      {unsent.map((p) => <div class="card card-pad" key={p.draftId}>
        <p>{unsentAllowanceText(p)}</p>
        <p class="mono">{p.txHash}</p>
        <Button size="sm" disabled={busy} onClick={() => void act(async () => {
          toast(allowanceResultText((await desktopAPI.retryAllowancePayment({ id: p.draftId })).status));
        })}>Retry sending</Button>
      </div>)}
      {(proposals.length > 0 || review) && <>
        {!conversationId && <>
          <h3 class="card-title">Payment drafts</h3>
          <p class="field-help">Review or discard a draft in the chat that made it.</p>
        </>}
        {/* Oldest draft first, so D1 sits above D2. */}
        {!review && proposals.filter((p) => !conversationId || !canPrepare(p)).sort((a, b) => (a.ref ?? "").localeCompare(b.ref ?? "", undefined, { numeric: true })).map(draftCard)}
        {conversationId && !review && nextDraft && !error && <p class="field-help" role="status">{walletBusy ? "Finish the current wallet approval to review the next draft." : "Preparing payment review…"}</p>}
        {review && stale && <Banner tone="warning" title={stale.title} actions={
          <Button size="sm" disabled={busy} onClick={() => refreshSimulation(review)}>Refresh simulation</Button>
        }>
          {stale.detail ?? "Your wallet did not open. Refresh the simulation for a new review."}
        </Banner>}
        {review && stale && !staleClosed && <StaleReviewDialog copy={stale} busy={busy} onClose={() => setStaleClosed(true)}
          onRefresh={() => { setStaleClosed(true); refreshSimulation(review); }} />}
        {review ? <ReviewCard review={review} busy={busy || walletBusy} stale={!!stale} onRefresh={() => refreshSimulation(review)} onBack={() => void act(async () => {
          for (const id of new Set(review.legs.map((leg) => leg.draft))) await desktopAPI.discardPayment({ id });
          setReview(null);
          setStale(null);
        })} onDiscardLeg={(legId) => void act(async () => {
          // shortcut: a draft with several transfers loses all of them, since Go discards whole drafts.
          // The draft list then changes, and the review of the remaining drafts opens on its own.
          const discarded = review.legs.find((l) => l.id === legId)?.draft;
          if (!discarded) return;
          await desktopAPI.discardPayment({ id: discarded });
          setReview(null);
          setStale(null);
        })} onReviseTransfer={(legId, changes) => void act(async () => {
          const revisedDraft = review.legs.find((l) => l.id === legId)?.draft;
          const { proposal } = await desktopAPI.revisePaymentTransfer({ id: legId, ...changes });
          const ids = [...new Set(review.legs.map((l) => l.draft === revisedDraft ? proposal.id : l.draft))];
          setReview(null);
          setStale(null);
          await refresh();
          setReview((await desktopAPI.preparePayment({ ids })).review);
        })} onReviseAmount={(legId, amount) => void act(async () => {
          // A revised amount closes the leg's draft and saves a new one, so review the new
          // draft in its place, with the other drafts of the review.
          const revisedDraft = review.legs.find((l) => l.id === legId)?.draft;
          const { proposal } = await desktopAPI.revisePaymentAmount({ id: legId, amount });
          const ids = [...new Set(review.legs.map((l) => (l.draft === revisedDraft ? proposal.id : l.draft)))];
          setStale(null);
          try {
            setReview((await desktopAPI.preparePayment({ ids })).review);
          } catch (err) {
            // The amount changed, so the old review cannot open the wallet; leave it.
            setReview(null);
            throw err;
          }
        })} onApprove={(privateNote, acknowledgeContracts, acknowledgeNames, confirmSpokenAmounts, gasSpeed) => void act(async () => {
          const trimmedNote = privateNote.trim();
          let operation;
          try {
            ({ operation } = await desktopAPI.approvePayment({
              id: review.id,
              riskHash: review.riskHash,
              ...(gasSpeed ? { gasSpeed } : {}),
              ...(trimmedNote ? { privateNote: trimmedNote } : {}),
              ...(acknowledgeContracts ? { acknowledgeContracts } : {}),
              ...(acknowledgeNames ? { acknowledgeNames } : {}),
              ...(confirmSpokenAmounts.length ? { confirmSpokenAmounts } : {}),
            }));
          } catch (err) {
            if (refreshCodes.has(errorCode(err))) {
              setStale(describeThrown(err));
              return;
            }
            throw err;
          }
          store.set((s) => ({ wallet: s.wallet ? { ...s.wallet, activeOperation: operation } : null }));
          setReview(null);
          await refreshWallet();
          if (!conversationId) navigate({ view: "wallet" });
        })} onUseAllowance={() => void act(async () => {
          let result;
          try {
            result = await desktopAPI.payDraftWithGrant({ id: review.legs[0]!.draft, reviewId: review.id, riskHash: review.riskHash });
          } catch (err) {
            switch (allowanceRefusal(errorCode(err))) {
              case "refresh":
                setStale(describeThrown(err));
                return;
              case "withdraw": {
                const { allowance: _withdrawn, ...rest } = review;
                setReview(rest);
              }
            }
            throw err;
          }
          setReview(null);
          toast(allowanceResultText(result.status));
        })} /> : null}
      </>}
      {!conversationId && <>
        {!payments && !error && <p role="status">Loading payment activity…</p>}
        {payments && !payments.pending?.length && !payments.receipts?.length && !ended.length && <p class="group-desc">No payment attempts yet.</p>}
        {(payments?.pending ?? []).map((p) => <div class="card card-pad" key={p.reviewId}>
          <h3 class="card-title">{p.state} {outcomeLabel(p.outcome) && <Badge tone="warning">{outcomeLabel(p.outcome)}</Badge>}</h3>
          <p class="mono">{p.txHash || p.reviewId}</p>
          {p.replacedBy && <p class="field-help">Replaced by <span class="mono">{p.replacedBy}</span></p>}
          {p.privateNote && <p class="field-help">Private note (local only): {p.privateNote}</p>}
          <Button size="sm" disabled={busy} onClick={() => void act(async () => { await desktopAPI.trackPayment({ id: p.reviewId }); })}>Check status</Button>
        </div>)}
        {ended.filter((p) => !payments?.pending?.some((x) => x.reviewId === p.reviewId)).map((p) => <div class="card card-pad" key={p.reviewId}>
          <h3 class="card-title">{endedPaymentText(p.state)}</h3>
          <p class="mono">{p.txHash || p.reviewId}</p>
          <p class="field-help">This entry stays until you quit Verity.</p>
        </div>)}
        {(payments?.receipts ?? []).map((r) => <div class="card card-pad" key={r.reviewId + r.txHash}>
          <h3 class="card-title">
            {r.status} · {chainName(r.chainId)}{" "}
            {r.feeEdited && <Badge tone="warning">Fee changed in wallet</Badge>}
            {outcomeLabel(r.outcome) && <Badge tone="warning">{outcomeLabel(r.outcome)}</Badge>}
          </h3>
          <p class="mono">{r.txHash}</p>
          {r.replacedBy && r.replacedBy !== r.txHash && <p class="field-help">Replaced by <span class="mono">{r.replacedBy}</span></p>}
          <p>Actual fee {formatWeiETH(r.actualFeeWei)} ({r.actualFeeWei} wei)</p>
          <p>Quoted max fee/gas {formatWeiGwei(r.quotedFeeCapWei)} · Signed max fee/gas {formatWeiGwei(r.signedFeeCapWei)}</p>
          {r.privateNote && <p class="field-help">Private note (local only): {r.privateNote}</p>}
          {(r.logFindings ?? []).map((finding) => <p key={finding}>{finding}</p>)}
          <ReceiptDetails receipt={r} />
        </div>)}
      </>}
    </section>
  );
}

// The pop-up for a review that went out of date at the check before the wallet: the reason,
// Refresh simulation and Not now. The panel's banner stays after Not now.
function StaleReviewDialog({ copy, busy, onRefresh, onClose }: { copy: ErrorCopy; busy: boolean; onRefresh: () => void; onClose: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const previous = document.activeElement as HTMLElement | null;
    const modal = dialog.current;
    modal?.showModal();
    return () => {
      modal?.close();
      previous?.focus({ preventScroll: true });
    };
  }, []);
  return (
    <dialog class="rmodal open receipt-modal" ref={dialog} aria-labelledby="stale-review-title" onCancel={(e) => { e.preventDefault(); onClose(); }}
      onClick={(e) => { if (e.target === e.currentTarget) onClose(); }}>
      <div class="rm-in rp-box receipt-dialog">
        <h2 id="stale-review-title">{copy.title}</h2>
        <p class="field-help">{copy.detail ?? "Your wallet did not open. Refresh the simulation for a new review."}</p>
        <div class="receipt-actions">
          <Button variant="primary" disabled={busy} onClick={onRefresh}>Refresh simulation</Button>
          <Button disabled={busy} onClick={onClose}>Not now</Button>
        </div>
      </div>
    </dialog>
  );
}
