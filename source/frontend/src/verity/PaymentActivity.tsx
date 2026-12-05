import { useState } from "preact/hooks";
import type { PaymentProposal, PaymentReceipt } from "../bridge/api";
import { addDecimals, chainName, formatWeiETH, formatWeiGwei, shortAddress } from "../lib/format";
import { useStore } from "../lib/store";
import { store, restoreToComposer } from "../state/app";
import { DownloadReceiptButton, ReceiptDetails, receiptText, openPaymentExplorer } from "./ReceiptDetails";
import { copyText } from "./copy";
import { usePaymentDisplay } from "./usePaymentDisplay";
import { ICopy, LogoMark } from "./icons";
import { TokBadge } from "./overview/TokBadge";
import { actionNames } from "../views/PaymentView";
import { activities, openPayment, PAYMENT_STEPS, paymentActivity, paymentPane, paymentProgress, receiptTotal, type PaymentActivity } from "./paymentState";

// Uses the reviewed asset and amount; batch payments retain their individual legs.
function summary(payment: PaymentActivity): string {
  const legs = payment.details?.legs ?? [];
  return legs.length === 1 ? `${legs[0]!.amount} ${legs[0]!.asset}` : legs.length ? `${legs.length} ${payment.details?.transfer ? "transfers" : "calls"}` : "Payment";
}

function recipient(payment: PaymentActivity): string {
  const legs = payment.details?.legs ?? [];
  return legs.length === 1 ? legs[0]!.name || shortAddress(legs[0]!.to) : legs.length ? "multiple recipients" : "your recipient";
}

function Token({ payment }: { payment: PaymentActivity }) {
  return <span class="ethi tkh"><TokBadge sym={payment.details?.legs[0]?.asset ?? "Others"} size={40} /></span>;
}

export function PaymentStatus({ payment }: { payment: PaymentActivity }) {
  const status = paymentProgress(payment);
  return <span class={`pill ${status.success ? "ok" : status.failed ? "bad" : ""}`} role="status">{status.label}</span>;
}

// The compact chat card opens the same tracked payment in the drawer.
export function PaymentMini({ payment, conversationId }: { payment: PaymentActivity; conversationId: string }) {
  const selected = useStore(paymentPane, (s) => s.open && s.conversationId === conversationId && s.reviewId === payment.reviewId);
  const status = paymentProgress(payment);
  // A typed call, such as a bridge or an LP close, is not a payment to a recipient.
  const call = !!payment.details && !payment.details.transfer && !payment.details.allowance && !payment.details.grantId;
  return <button type="button" class={`txmini${selected ? " on" : ""}`} aria-controls="xpane" aria-expanded={selected} onClick={() => openPayment(conversationId, payment.reviewId)}>
    <Token payment={payment} /><span class="ti"><b>{call ? (status.success ? "Confirmed" : status.failed ? "Transaction" : "Sending") : status.success ? "Paid" : status.failed ? "Payment" : "Sending"} {summary(payment)}</b><small>{call ? "with contract" : "to"} {recipient(payment)} · {status.label}{(payment.details?.allowance || payment.details?.grantId) ? " · allowance" : ""}</small></span>
    <span class="tm-r"><PaymentStatus payment={payment} /></span><span class="cv" aria-hidden="true">→</span>
    <span class={`tm-bar${status.success ? " ok" : ""}`}><i style={{ width: `${status.stage / PAYMENT_STEPS.length * 100}%` }} /></span>
  </button>;
}

// Dismissing a tray item only hides its summary; it never cancels a payment.
export function PaymentTray({ conversationId }: { conversationId: string }) {
  const list = useStore(paymentActivity, (s) => s.conversationId === conversationId ? s.payments : null);
  const [dismissed, setDismissed] = useState<string[]>([]);
  const payment = activities(list).filter((p) => !dismissed.includes(`${conversationId}:${p.reviewId}:${paymentProgress(p).label}`)).at(-1);
  if (!payment) return null;
  const status = paymentProgress(payment);
  return <div class={`payment-tray tr-i on${status.success ? " ok" : ""}`}>
    <div class="tpill"><button class="payment-tray-open" type="button" onClick={() => openPayment(conversationId, payment.reviewId)} aria-controls="xpane">
      <Token payment={payment} /><span class="tp-t"><b>{status.success ? "Sent" : "Payment"} {summary(payment)}</b><small>to {recipient(payment)} · {status.label.toLowerCase()}</small></span>
      <span class="tp-bar"><i style={{ width: `${status.stage / PAYMENT_STEPS.length * 100}%` }} /></span><PaymentStatus payment={payment} />
    </button><button type="button" class="xbtn tp-x" aria-label="Dismiss payment summary" onClick={() => setDismissed((ids) => [...ids, `${conversationId}:${payment.reviewId}:${status.label}`])}>×</button></div>
  </div>;
}

// Prints only public, verified transaction facts, excluding private wallet notes.
function PrintedReceipt({ receipt }: { receipt: PaymentReceipt }) {
  const details = receipt.details;
  const total = receiptTotal(receipt);
  const display = usePaymentDisplay(receipt.chainId);
  const legs = details?.legs ?? [];
  const batch = legs.length > 1;
  const names = [...new Set(legs.map((leg) => display.recipient(leg.to, leg.name).label))];
  const sent = legs.length && legs.every((leg) => leg.asset === "ETH") ? addDecimals(legs.map((leg) => leg.amount)) : null;
  return <section class="rp-box printing" aria-label="Payment receipt"><div class="rp-ready"><b>Your receipt is ready</b><DownloadReceiptButton receipt={receipt} /><button type="button" class="btn" onClick={() => void copyText(receiptText(receipt), "Receipt copied for sharing")}><ICopy /> Share</button></div>
    <div class="rp-print"><span class="rp-slot" /><div class="rp-clip"><div class="rp-paper">
      <div class="receipt-paper"><header><b><LogoMark />Verity</b><small>REF {receipt.reviewId.slice(0, 16)}<br />{details?.updatedAtMs ? <>{new Date(details.updatedAtMs).toLocaleString()}<br /></> : null}{chainName(receipt.chainId)} · CHAIN {receipt.chainId}</small></header>
        <div class="receipt-parties"><div><label>[ FROM ]</label><b>Your wallet</b><small>{details?.from ?? "Unavailable"}</small></div><div><label>[ TO ]</label><b>{names.join(" and ") || recipient(receipt)}</b><small>{batch ? "Listed below" : details?.legs[0]?.to ?? "Unavailable"}</small></div></div>
        <div class="receipt-line receipt-label"><span>DESCRIPTION</span><span>AMOUNT</span></div>
        {batch && <div class="receipt-batch-title"><b>{[...new Set(legs.map((leg) => leg.asset))].join(" / ")} batch · {legs.length} transfers</b><small>Sent together, approved in your browser wallet</small></div>}
        {legs.map((leg) => <div class="receipt-line" key={leg.id}><span><b>{batch ? display.recipient(leg.to, leg.name).label : details?.transfer ? "Transfer" : "Transaction"}</b>{batch && <small>{shortAddress(leg.to)}</small>}</span><span>{leg.amount} {leg.asset}{display.usd(leg.amount, leg.asset) && <small title={display.quoteTitle}>≈ {display.usd(leg.amount, leg.asset)}</small>}</span></div>)}
        {batch && sent && <div class="receipt-line receipt-subtotal"><span>Sent to recipients</span><span>{sent} ETH</span></div>}
        {(details?.allowance || details?.grantId) && <small>Paid under allowance by the delegate key</small>}
        <div class="receipt-line"><span>Network fee</span><span>{formatWeiETH(receipt.actualFeeWei)}</span></div>
        {total && <div class="receipt-line receipt-total"><span>Total</span><b>{total}{display.usd(total.replace(/ ETH$/, "")) && <small title={display.quoteTitle}>≈ {display.usd(total.replace(/ ETH$/, ""))} USD</small>}</b></div>}
        <div class="receipt-chain"><div><label>[ ON-CHAIN ]</label><small>BLOCK <b>{receipt.blockNumber ? `#${receipt.blockNumber.toLocaleString()}` : "Unavailable"}</b></small><small>GAS <b>{receipt.effectiveGasPriceWei ? formatWeiGwei(receipt.effectiveGasPriceWei) : "Unavailable"}</b></small></div><div><label>[ SETTLEMENT ]</label><small>PAID BY <b>{(details?.allowance || details?.grantId) ? "Delegate key" : "Your wallet"}</b></small></div></div>
        <label>TRANSACTION HASH</label><div class="receipt-hash">{receipt.txHash}</div><footer>VERIFY THIS HASH ON A {chainName(receipt.chainId).toUpperCase()} BLOCK EXPLORER</footer>
      </div><svg class="receipt-teeth" viewBox="0 0 360 8" preserveAspectRatio="none" aria-hidden="true"><path d={`M0 0 H360 V2 ${Array.from({ length: 60 }, (_, i) => `L${360 - (i + 1) * 6} ${i % 2 ? 2 : 7}`).join(" ")} Z`} /></svg>
    </div></div></div></section>;
}

// Keeps signing controls in PaymentView while presenting live tracking after dispatch.
export function PaymentDetail({ payment, conversationId }: { payment: PaymentActivity; conversationId: string }) {
  const status = paymentProgress(payment);
  const receipt = "status" in payment ? payment : null;
  const captions = [(payment.details?.allowance || payment.details?.grantId) ? "delegate key" : "wallet", payment.txHash ? shortAddress(payment.txHash) : "Awaiting wallet", receipt?.blockNumber ? `block #${receipt.blockNumber.toLocaleString()}` : ""];
  const chainId = receipt?.chainId ?? payment.details?.chainId;
  const canExplore = chainId === 11155111 && /^0x[0-9a-fA-F]{64}$/.test(payment.txHash ?? "");
  const leg = payment.details?.transfer && payment.details.legs.length === 1 ? payment.details.legs[0] : undefined;
  return <>
    <section class={`rcard in-pane${status.success ? " success" : ""}${status.failed ? " cancelled" : ""}`} aria-label="Payment progress">
      <div class="rc-b"><div class="amt"><Token payment={payment} /><div><b>{summary(payment)}</b><small>to <span class="tw">{recipient(payment)}</span></small></div></div>
        <div class="track" aria-label={`Payment ${status.label}`}>
          {PAYMENT_STEPS.map((label, i) => <div class={`tk${i < status.stage ? " done" : i === status.stage && !status.failed ? " now" : ""}${i === PAYMENT_STEPS.length - 1 && status.success ? " fin" : ""}`} key={label}><span class="nd" aria-hidden="true">✓</span>{label}<small>{captions[i]}</small></div>)}
        </div>
        <div class="rc-stats"><div><small>Transaction hash</small>{canExplore ? <button class="h payment-hash" type="button" title={payment.txHash} aria-label="View transaction on explorer" onClick={() => void openPaymentExplorer(chainId!, payment.txHash!)}>{shortAddress(payment.txHash!)}</button> : <b title={payment.txHash}>{payment.txHash ? shortAddress(payment.txHash) : "Awaiting submission"}</b>}</div><div><small>Network fee</small><b>{receipt ? formatWeiETH(receipt.actualFeeWei) : status.success || status.failed ? "Unavailable" : "Pending"}</b>{(payment.details?.allowance || payment.details?.grantId) && <em>paid by delegate</em>}</div></div>
        {status.failed && <p class="payment-failure" role="status">{status.label}. This payment has not completed successfully.</p>}
      </div>
      <div class="rc-f"><div class="rc-acts">{leg && <button type="button" class="btn" onClick={() => restoreToComposer(conversationId, `Send ${leg.amount} ${leg.asset} to ${leg.to}`)}>Send again</button>}{receipt && <ReceiptDetails receipt={receipt} label="Details →" />}</div>{payment.details?.updatedAtMs && <p class="note">Updated at {new Date(payment.details.updatedAtMs).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })}</p>}</div>
    </section>
    {receipt && status.success && <PrintedReceipt key={`${receipt.reviewId}:${receipt.txHash}`} receipt={receipt} />}
    <PaymentFacts payment={payment} conversationId={conversationId} />
  </>;
}

// Shows receipt facts and the recorded payment events using the reference's detail blocks.
function PaymentFacts({ payment, conversationId }: { payment: PaymentActivity; conversationId: string }) {
  const events = useStore(store, (s) => s.events[conversationId]);
  const recorded = (events ?? []).filter((e) => e.reviewId === payment.reviewId);
  const receipt = "status" in payment ? payment : null;
  const status = paymentProgress(payment);
  const legs = payment.details?.legs ?? [];
  const delegated = payment.details?.allowance || payment.details?.grantId;
  return <div class="xp-det"><div class="xd">
    <section class="blk"><h4>Details</h4>
      {legs.map((leg) => <div class="kv" key={leg.id}><span>To</span><b title={leg.to}>{leg.name ? `${leg.name} · ` : ""}{shortAddress(leg.to)}</b></div>)}
      <div class="kv"><span>Token</span><b>{[...new Set(legs.map((l) => l.asset))].join(", ") || "Unavailable"}</b></div>
      <div class="kv"><span>Approved by</span><b>{delegated ? "Delegate key" : "You"}</b></div>
      {payment.txHash && <div class="kv"><span>Hash</span><button class="hlink" type="button" title={payment.txHash} onClick={() => void copyText(payment.txHash!, "Transaction hash copied")}>{shortAddress(payment.txHash)} <ICopy /></button></div>}
      {receipt?.blockNumber && <div class="kv"><span>Block</span><b>#{receipt.blockNumber.toLocaleString()}</b></div>}
    </section>
    <section class="blk"><h4>Fee</h4>
      <div class="kv"><span>Gas price</span><b>{receipt?.effectiveGasPriceWei ? formatWeiGwei(receipt.effectiveGasPriceWei) : "Pending"}</b></div>
      <div class="kv"><span>Network fee</span><b>{receipt ? formatWeiETH(receipt.actualFeeWei) : "Pending"}</b></div>
      <div class="kv"><span>Paid by</span><b>{delegated ? "Delegate key" : "Your wallet"}</b></div>
      {receipt?.feeEdited && <p class="field-help">Fee changed in wallet</p>}
    </section>
    <section class="blk payment-timeline"><h4>Timeline</h4><div class="tl">
      {recorded.length ? recorded.map((event) => <div class="tl-i" key={event.id}><span class="ic" aria-hidden="true">✓</span><div class="tl-c"><span class="t" title={event.text}>{event.kind === "approved" ? "Approved · wallet opened for signing" : event.kind === "submitted" ? "Submitted to the network" : event.text}{event.kind === "submitted" && event.txHash && <small class="timeline-hash" title={event.txHash}>{shortAddress(event.txHash)}</small>}</span></div></div>) : <>
        {PAYMENT_STEPS.slice(0, status.stage).map((label, i) => <div class={`tl-i${status.success && i === 2 ? " fin" : ""}`} key={label}><span class="ic" aria-hidden="true">✓</span><span class="t">{label}{i === 2 && receipt?.blockNumber ? ` in block #${receipt.blockNumber.toLocaleString()}` : ""}</span></div>)}
        {!status.success && <div class={`tl-i${status.failed ? " x" : " run"}`}><span class="ic" aria-hidden="true">{status.failed ? "×" : ""}</span><span class="t">{status.label}</span></div>}
      </>}
    </div></section>
  </div></div>;
}

// Keeps a prepared draft visible in the chat until the user reviews or discards it.
export function DraftMini({ drafts, conversationId }: { drafts: PaymentProposal[]; conversationId: string }) {
  const draft = drafts[0]!;
  const count = drafts.reduce((n, p) => n + (p.calls?.length || 1), 0);
  // A call draft names its action and what it moves, not a recipient.
  const call = count === 1 ? draft.call : undefined;
  const moves = call ? (call.sends.length ? call.sends : call.receives)[0] : undefined;
  const open = useStore(paymentPane, (s) => s.open && s.conversationId === conversationId && !s.reviewId);
  return <button type="button" class={`txmini ask${open ? " on" : ""}`} aria-controls="xpane" aria-expanded={open}
    onClick={() => paymentPane.set({ conversationId, reviewId: "", draftId: draft.id, open: true })}>
    <span class="ethi tkh"><TokBadge sym={(call ? moves?.split(" ").at(-1) : draft.asset) ?? "Others"} size={40} /></span><span class="ti"><b>Review {count > 1 ? `${count} payments` : call ? `${draft.ref ? draft.ref + " · " : ""}${actionNames[call.action] ?? call.action.replaceAll("_", " ")}` : `${draft.amount ?? ""} ${draft.asset ?? "payment"}`}</b><small>{count > 1 ? "Review and approve together" : call ? (call.sends.length ? `Sends ${call.sends.join(", ")}` : `You receive ${call.receives.join(", ")}`) : `to ${draft.name || (draft.recipient ? shortAddress(draft.recipient) : "your recipient")}`}</small></span>
    <span class="pill wait">Awaiting approval</span><span class="cv" aria-hidden="true">→</span>
  </button>;
}
