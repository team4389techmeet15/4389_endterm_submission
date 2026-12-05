import { useEffect, useState } from "preact/hooks";
import type { CallDraftView, DecodedCall, PaymentReview } from "../bridge/api";
import { gasPreference, gasSpeeds, type GasSpeed } from "../lib/gasSpeed";
import { addDecimals, chainName, formatWeiETH, shortAddress } from "../lib/format";
import { useNow } from "../lib/hooks";
import { allowanceText, canUseAllowance } from "../lib/review";
import { Button, Checkbox, TextField } from "../ui/controls";
import { TokBadge } from "../verity/overview/TokBadge";
import { HoldButton } from "../verity/HoldButton";
import { nativeTotal } from "../verity/paymentState";
import { ContactAvatar } from "../verity/ContactAvatar";
import { usePaymentDisplay } from "../verity/usePaymentDisplay";
import { Banner } from "../ui/feedback";

function callText(call: DecodedCall): string {
  switch (call.kind) {
    case "atomic_batch":
      return "One atomic batch from your account, which runs the calls below together";
    case "native_transfer":
      return `Send ${call.amount} ETH to ${call.recipient}`;
    case "erc20_transfer":
      return `Transfer ${call.amount} ${call.asset} to ${call.recipient} through the token contract ${call.target}`;
    case "erc20_approve":
      return `Allow ${call.recipient} to spend exactly ${call.amount} ${call.asset} through the token contract ${call.target}`;
    case "uniswap_v2_eth_for_tokens":
      return `Swap ${call.amount} ETH on the Uniswap V2 router ${call.target}. The tokens go to ${call.recipient}`;
    case "uniswap_v2_tokens_for_eth":
      return `Sell ${call.amount} ${call.asset} on the Uniswap V2 router ${call.target}. The ETH goes to ${call.recipient}`;
    default:
      return `Call ${call.target}`;
  }
}

// stale means this review can no longer open the wallet, for example because the sender's nonce changed.
// Spoken amounts (DA-58): the user types each spoken leg's amount before the wallet opens. Commas
// and trailing decimal zeros do not matter: "1,200" = "1200", "1.50" = "1.5". Go checks it again.

// approxETH rounds an estimated fee to 3 significant digits; amounts the user approves stay exact.
function approxETH(wei: string): string {
  return `${(Number(BigInt(wei)) / 1e18).toLocaleString("en-US", { maximumSignificantDigits: 3 })} ETH`;
}
export function sameAmount(typed: string, spoken: string): boolean {
  const norm = (v: string) => {
    const t = v.replaceAll(",", "").trim();
    return t.includes(".") ? t.replace(/0+$/, "").replace(/\.$/, "") : t;
  };
  return /^\d[\d,]*(\.\d+)?$/.test(typed.trim()) && norm(typed) === norm(spoken);
}

// A typed amount that is a positive number but not the spoken one can replace it: the user
// meant 50 and speech recognition heard 15. Go checks the amount again.
export function revisableAmount(typed: string, spoken: string): string | null {
  const t = typed.trim().replaceAll(",", "");
  if (!/^\d+(\.\d+)?$/.test(t) || !/[1-9]/.test(t) || sameAmount(t, spoken)) return null;
  return t;
}

// Shrinks a long amount so it stays on one line with its asset in a card's header.
function amountSize(text: string): { fontSize: string } | undefined {
  return text.length > 14 ? { fontSize: `${Math.max(18, Math.floor((30 * 14) / text.length))}px` } : undefined;
}

export function ReviewCard({ review, busy, stale = false, onBack, onRefresh, onApprove, onReviseAmount, onReviseTransfer, onUseAllowance, onDiscardLeg }: {
  review: PaymentReview; busy: boolean; stale?: boolean; onBack: () => void;
  // onRefresh asks for a fresh simulation of the same drafts.
  onRefresh: () => void;
  onReviseTransfer: (legId: string, changes: { amount?: string; contactId?: string }) => void;
  onReviseAmount: (legId: string, amount: string) => void;
  onApprove: (privateNote: string, acknowledgeContracts: boolean, acknowledgeNames: boolean, confirmSpokenAmounts: string[], gasSpeed?: GasSpeed) => void;
  // onUseAllowance pays the review's one draft from the allowance that Go offers (DA-57).
  onUseAllowance: () => void;
  // onDiscardLeg discards the draft of one payment in a batch and reviews the rest.
  onDiscardLeg?: (legId: string) => void;
}) {
  const now = useNow(true);
  const display = usePaymentDisplay(review.chainId);
  const batch = review.legs.length > 1;
  const atomic = (review.decodedCalls ?? []).some((c) => c.kind === "atomic_batch");
  const [gasSpeed, setGasSpeed] = useState<GasSpeed>(gasPreference.get().speed);
  const walletSetsFees = (review.decodedCalls ?? []).some((c) => c.kind === "atomic_batch") || review.legs.length > 1;
  const expired = now >= review.expiresAtMs;
  const [amountEdits, setAmountEdits] = useState<Record<string, string>>({});
  const amountDirty = review.legs.some((leg) => (amountEdits[leg.id] ?? leg.amount) !== leg.amount);
  const [privateNote, setPrivateNote] = useState("");
  const [contractAck, setContractAck] = useState(false);
  const [nameAck, setNameAck] = useState(false);
  const [spokenTyped, setSpokenTyped] = useState<Record<string, string>>({});
  // A pasted amount is confirmed the same way (paste provenance).
  const spokenLegs = review.legs.filter((l) => l.spoken || l.pasted);
  const spokenConfirmed = spokenLegs.every((l) => sameAmount(spokenTyped[l.id] ?? "", l.amount));
  const needsNameAck = (review.warningCodes ?? []).includes("ens_not_reverse");
  const contracts = review.contractRecipients ?? [];
  const needsContractAck = contracts.length > 0;
  const isRPCTrusted = review.simulation === "rpc_simulate_v1";
  const firstRecipient = (review.warningCodes ?? []).includes("first_recipient");
  const displayWarnings = (review.warnings ?? []).filter(
    (w) =>
      !(needsContractAck && w.startsWith("Recipient contract ") && w.includes(" has on-chain bytecode.")) &&
      !(firstRecipient && w.startsWith("First payment to this address")) &&
      !(needsNameAck && w.startsWith("This name's address does not name it back")) &&
      !(spokenLegs.length > 0 && w.startsWith("You spoke this amount")) &&
      !(spokenLegs.length > 0 && w.startsWith("This amount came from pasted text")),
  );

  useEffect(() => {
    setGasSpeed(gasPreference.get().speed);
    setContractAck(false);
    setNameAck(false);
    setSpokenTyped({});
    setPrivateNote("");
    setAmountEdits({});
  }, [review.id, review.riskHash]);

  const assets = [...new Set(review.legs.map((item) => item.asset))];
  const subtotals = assets.map((asset) => ({ asset, amount: addDecimals(review.legs.filter((item) => item.asset === asset).map((item) => item.amount)) }));
  const subtotalUSD = subtotals.length === 1 ? display.usd(subtotals[0]!.amount, subtotals[0]!.asset) : null;
  const leg = review.legs.length === 1 ? review.legs[0] : undefined;
  const total = review.legs.length > 0 && review.legs.every((item) => !item.swap && item.asset === "ETH")
    ? nativeTotal(addDecimals(review.legs.map((item) => item.amount)), review.maxNetworkFeeWei) : null;
  const disabled = amountDirty || busy || stale || expired || (needsContractAck && !contractAck) || (needsNameAck && !nameAck) || !spokenConfirmed;

  // The selected speed's fee at the review block; a batch leaves the fee to the wallet.
  const speedFee = review.gasSpeedFeesWei?.[gasSpeed];
  // Go discards whole drafts, so a payment that shares its draft is removed with the others and says so.
  // When one draft holds every payment, removing any is Discard all, so no button is shown.
  function removeButton(item: PaymentReview["legs"][number], index: number, onDiscard: (legId: string) => void) {
    const together = review.legs.flatMap((l, i) => (l.draft === item.draft ? [i + 1] : []));
    if (together.length === review.legs.length) return null;
    const label = together.length > 1 ? `Remove payments ${together.slice(0, -1).join(", ")} and ${together.at(-1)}` : `Remove payment ${index + 1}`;
    return <button type="button" class="xbtn leg-remove" aria-label={label} title={together.length > 1 ? `${label}: they come from one draft.` : label}
      disabled={busy} onClick={() => onDiscard(item.id)}>×</button>;
  }
  function amountField(item: PaymentReview["legs"][number], index: number) {
    const value = amountEdits[item.id] ?? item.amount;
    const valid = /^\d+(\.\d{1,36})?$/.test(value) && /[1-9]/.test(value);
    return <label class="review-amount" style={amountSize(`${value} ${item.asset}`)}><span class="visually-hidden">Amount for payment {index + 1}</span><input aria-label={`Amount for payment ${index + 1}`} value={value} inputMode="decimal" autoComplete="off" disabled={busy || stale || expired || !!item.swap}
      aria-invalid={!valid} style={{ width: `${Math.min(22, Math.max(4, value.length))}ch` }}
      onInput={(e) => setAmountEdits((old) => ({ ...old, [item.id]: e.currentTarget.value }))}
      onKeyDown={(e) => { if (e.key === "Enter") { e.preventDefault(); e.currentTarget.blur(); } if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); setAmountEdits((old) => ({ ...old, [item.id]: item.amount })); } }}
      onBlur={() => { if (valid && value !== item.amount) onReviseTransfer(item.id, { amount: value }); }} /><span>{item.asset}</span></label>;
  }
  function recipientField(item: PaymentReview["legs"][number], index: number) {
    const current = display.contacts.find((c) => c.address.toLowerCase() === item.to.toLowerCase());
    return <select class="review-recipient-select" aria-label={`Recipient for payment ${index + 1}`} value={current?.id ?? ""} disabled={busy || stale || expired || !!item.swap}
      onChange={(e) => { if (e.currentTarget.value) onReviseTransfer(item.id, { contactId: e.currentTarget.value }); }}>
      {!current && <option value="">{display.recipient(item.to, item.name).label}</option>}
      {display.contacts.map((contact) => <option value={contact.id} key={contact.id}>{contact.label} · {shortAddress(contact.address)}</option>)}
    </select>;
  }
  return <section class="rcard review-transfer" aria-label="Review transfer">
    <div class="rc-h"><span>{batch ? `Review ${review.legs.length} payments` : "Review transfer"}</span><span class="sp" /><span class="pill wait">Awaiting approval</span></div>
    <div class="rc-b">
      {!batch && <div class="amt"><span class="ethi tkh"><TokBadge sym={leg?.asset ?? "Others"} size={44} /></span><div><b>{leg && amountField(leg, 0)}</b><small>{chainName(review.chainId)}</small></div></div>}
      {batch && <div class="batch-summary" aria-label="Payment totals">
        <span class="batch-total-label">{subtotals.length === 1 ? "Total" : "Token totals"}</span>
        {subtotals.map((subtotal) => <div class="batch-total-asset" key={subtotal.asset}><TokBadge sym={subtotal.asset} size={44} /><b>{subtotal.amount} {subtotal.asset}</b></div>)}
        <small>{review.legs.length} payments · before network fees{subtotalUSD && <span title={display.quoteTitle}> · ≈ {subtotalUSD}</span>}</small>
        {subtotals.length > 1 && <small class="batch-price-unavailable">Combined USD estimate unavailable until all tokens are priced.</small>}
        {atomic && <span class="pill ok">✓ One wallet approval</span>}
      </div>}
      {batch && <div class="batch-recipients">{review.legs.map((item, index) => {
        const recipient = display.recipient(item.to, item.name);
        const usd = display.usd(item.amount, item.asset);
        return <div class="batch-recipient review-leg" key={item.id}>
          <ContactAvatar name={recipient.label} />
          <div class="batch-person"><b title={item.to}>{recipientField(item, index)}</b><small>{recipient.subtitle}</small></div>
          <div class="batch-value"><b>{amountField(item, index)}</b>{usd && <small title={display.quoteTitle}>≈ {usd}</small>}</div>
          {onDiscardLeg && removeButton(item, index, onDiscardLeg)}
        </div>;
      })}</div>}
      <div class="rc-rows">
        {leg && <div class="rc-row"><span>To</span><b title={leg.to}>{recipientField(leg, 0)}<small class="mono">{leg.name ? shortAddress(leg.to) : "External address"}</small></b></div>}
        {!batch && <div class="rc-row"><span>From</span><b>Your wallet<small class="mono" title={review.from}>{shortAddress(review.from)}</small></b></div>}
        <div class="rc-row speed-row"><span>Speed</span><fieldset class="gas-speed-select" disabled={busy || stale || expired}>
          <legend class="visually-hidden">Gas speed</legend>
          <div class="gasg">{gasSpeeds.map((s) => <button type="button" key={s.id} title={review.gasSpeedFeesWei?.[s.id] ? `≈ ${approxETH(review.gasSpeedFeesWei[s.id]!)}` : s.hint} aria-pressed={gasSpeed === s.id} onClick={() => setGasSpeed(s.id)}>{s.id === "low" ? "Slow" : s.id === "mid" ? "Normal" : "Fast"}</button>)}</div>
        </fieldset></div>
        {speedFee
          ? <div class="rc-row"><span>Network fee</span><b>≈ {approxETH(speedFee)}<small>Up to {formatWeiETH(review.maxNetworkFeeWei)}. Check the final fee in your wallet</small></b></div>
          : <div class="rc-row"><span>Maximum network fee</span><b>{formatWeiETH(review.maxNetworkFeeWei)}{display.usd(formatWeiETH(review.maxNetworkFeeWei).replace(/ ETH$/, "")) && <small title={display.quoteTitle}>≈ {display.usd(formatWeiETH(review.maxNetworkFeeWei).replace(/ ETH$/, ""))}{batch ? ` for all ${review.legs.length}` : ""}</small>}<small>Check the final fee in your wallet</small></b></div>}
        {total && <div class="rc-row tot"><span>Maximum total</span><b>{total}{display.usd(total.replace(/ ETH$/, "")) && <small title={display.quoteTitle}>≈ {display.usd(total.replace(/ ETH$/, ""))}</small>}</b></div>}
      </div>
      {amountDirty && <p class="field-help" role="status">Finish editing the amount and press Enter to simulate the change. Use a positive decimal amount; Escape restores the reviewed value.</p>}
      <p class="field-help">{walletSetsFees ? "Speed shows an estimate. Set the final batch fee in your wallet." : "Estimated fees stay within the reviewed maximum. Confirm the final fee in your wallet."}</p>
      <div class="checks">{batch && <div class="chk"><span class="ic" aria-hidden="true">✓</span>All {review.legs.length} recipients resolved</div>}<div class="chk"><span class="ic" aria-hidden="true">✓</span>{batch && atomic ? "Simulated as one batch: all succeed, or none are sent" : "Simulation succeeded"}</div><div class="chk"><span class="ic" aria-hidden="true">✓</span>{atomic ? `Your wallet approves all ${review.legs.length} transfers together` : isRPCTrusted ? "RPC-trusted simulation" : "Local Anvil simulation"}</div></div>
      <details class="review-details"><summary>Transaction details <span aria-hidden="true">↗</span></summary><div class="review-details-body">
      <p class="field-help">From <span class="mono">{review.from}</span></p>
      <p class="field-help">Review hash <span class="mono">{review.riskHash.slice(0, 12)}</span></p>
    <ol>{review.legs.map((leg) => <li key={leg.id}>
      {leg.swap ? <>Swap {leg.amount} {leg.asset} {leg.swap} through router <span class="mono">{leg.to}</span></> : <>
      {leg.amount} {leg.asset} to {leg.name ? <><strong>{leg.name}</strong> (<span class="mono">{leg.to}</span>)</> : <span class="mono">{leg.to}</span>}</>}
      {leg.conversion && <p class="field-help">{leg.conversion}</p>}
    </li>)}</ol>
    {!!review.decodedCalls?.length && <>
      <h4>Calls your wallet will sign</h4>
      <ol aria-label="Calls your wallet will sign">
        {review.decodedCalls.map((call, i) => <li key={i}>{callText(call)}</li>)}
      </ol>
    </>}
    {!!review.balanceDeltas?.length && <>
      <h4>Balance changes in the simulation</h4>
      <ul aria-label="Balance changes in the simulation">
        {review.balanceDeltas.map((d) => <li key={d.account + d.asset}>
          <span class="mono" title={d.account}>{shortAddress(d.account)}</span> {d.asset}: {d.delta} ({d.before} to {d.after})
          {d.afterMaxFee && <span class="field-help"> · {d.afterMaxFee} {d.asset} if the maximum network fee is paid</span>}
        </li>)}
      </ul>
    </>}
    {review.pinnedBlock && review.pinnedBlock.number > 0 && <p class="field-help">
      Simulated at block {review.pinnedBlock.number} <span class="mono" title={review.pinnedBlock.hash}>{shortAddress(review.pinnedBlock.hash)}</span>
    </p>}
      <p class="field-help">Fee cap {formatWeiETH(review.feeCapWei)}</p>
      {!!review.public?.length && <><h4>Public on-chain information</h4><ul class="public-tags">{review.public.map((item) => <li class="public-tag" key={item}>{item.replaceAll("_", " ")}</li>)}</ul></>}
      </div></details>
    {isRPCTrusted && (
      <Banner tone="warning" title="RPC-trusted simulation">
        Simulated via your configured RPC provider (eth_simulateV1) instead of a local Anvil fork.
      </Banner>
    )}
    {firstRecipient && (
      <Banner tone="warning" title="First payment to this address">
        You have not paid this address on this network, and it is not a saved contact. Check it with the recipient.
      </Banner>
    )}
    {needsNameAck && (
      <Banner tone="warning" title="The name does not point back">
        <p>
          {review.legs.filter((l) => l.name).map((l) => l.name).join(", ")} may now belong to someone else: its address does not name it back. Check the address with the recipient.
        </p>
        <Checkbox
          label="I checked the address of this name"
          checked={nameAck}
          disabled={busy || expired}
          onChange={setNameAck}
        />
      </Banner>
    )}
    {needsContractAck && (
      <Banner tone="warning" title="Contract recipient detected">
        <p>
          On-chain bytecode exists at {contracts.map((c) => c).join(", ")}. Confirm you intend to send funds to a smart contract.
        </p>
        <Checkbox
          label="I confirm I intend to send funds to this smart contract"
          checked={contractAck}
          disabled={busy || expired}
          onChange={setContractAck}
        />
      </Banner>
    )}
    {spokenLegs.map((leg) => {
      const typed = spokenTyped[leg.id] ?? "";
      const revised = revisableAmount(typed, leg.amount);
      return <Banner key={leg.id} tone="warning" title={leg.spoken ? "Confirm spoken amount" : "Confirm pasted amount"}>
        <p class="spoken-amount-value">{leg.amount} {leg.asset}</p>
        <TextField
          label="Type the amount to confirm"
          value={typed}
          disabled={busy || expired}
          onInput={(v) => setSpokenTyped((m) => ({ ...m, [leg.id]: v }))}
        />
        {typed && !sameAmount(typed, leg.amount) && <p class="field-help" role="alert">
          Doesn't match {leg.amount}.{revised ? "" : " Type a number."}
        </p>}
        {revised && <Button size="sm" disabled={busy || expired} onClick={() => onReviseAmount(leg.id, revised)}>
          Use {revised} {leg.asset} instead
        </Button>}
      </Banner>;
    })}
    {displayWarnings.map((warning) => <p class="field-help" key={warning}>{warning}</p>)}
    <details class="private-note"><summary>Add a private note</summary><TextField
      label="Private note (optional, stays on this device)"
      help="Saved locally with your receipt. Never sent to the model or Ethereum RPC."
      value={privateNote}
      maxLength={500}
      disabled={busy || expired}
      onInput={setPrivateNote}
    /></details>
    {review.allowance && <p class="field-help">{allowanceText(review.allowance)}</p>}
    </div>
    <div class="rc-f"><div class="rc-acts">
      <Button disabled={busy} onClick={onBack}>{batch ? "Discard all" : "Discard draft"}</Button>
      {expired && !stale && <Button disabled={busy} onClick={onRefresh}>Refresh simulation</Button>}
      {review.allowance && <Button disabled={!canUseAllowance(review, busy, stale, now)} onClick={onUseAllowance}>Use allowance</Button>}
      <HoldButton label={batch ? `Hold to send all ${review.legs.length}` : "Hold to confirm"} key={review.id + review.riskHash} disabled={disabled} onConfirm={() => onApprove(privateNote, needsContractAck && contractAck, needsNameAck && nameAck,
          spokenLegs.map((l) => (spokenTyped[l.id] ?? "").trim()), walletSetsFees ? undefined : gasSpeed)} />
    </div><p class="note">{expired ? "Review expired" : `Review expires at ${new Date(review.expiresAtMs).toLocaleTimeString()}`} · Your wallet approves the final transaction.</p></div>
  </section>;
}

// A call draft, such as a bridge, in the transfer card's form: what it sends and receives,
// the contract, the most its fee can be, then Discard draft and Hold to confirm. Approval
// prepares the call again in Go and shows the native dialog before the wallet opens.
export function CallReviewCard({ title, call, chainId, busy, onDiscard, onApprove }: {
  title: string; call: CallDraftView; chainId: number | undefined; busy: boolean; onDiscard: () => void; onApprove: () => void;
}) {
  // A call that sends nothing, such as a withdrawal, heads with what it receives.
  const head = call.sends.length ? call.sends : call.receives;
  const asset = (head[0] ?? "").split(" ").at(-1) || "Others";
  return <section class="rcard review-transfer" aria-label={title}>
    <div class="rc-h"><span>{title}</span><span class="sp" /><span class="pill wait">Awaiting approval</span></div>
    <div class="rc-b">
      <div class="amt"><span class="ethi tkh"><TokBadge sym={asset} size={44} /></span><div><b style={amountSize(head.join(", "))}>{head.join(", ") || title}</b><small>{[call.sends.length ? "" : "You receive", chainId !== undefined ? chainName(chainId) : ""].filter(Boolean).join(" · ")}</small></div></div>
      <div class="rc-rows">
        {call.sends.length > 0 && <div class="rc-row"><span>Receives</span><b>{call.receives.join(", ") || "Nothing"}</b></div>}
        <div class="rc-row"><span>From</span><b>Your wallet</b></div>
        <div class="rc-row"><span>Contract</span><b><span class="mono" title={call.target}>{shortAddress(call.target)}</span></b></div>
        <div class="rc-row"><span>Maximum network fee</span><b>{formatWeiETH(call.maxFeeWei)}<small>Check the final fee in your wallet</small></b></div>
      </div>
      {call.condition && <p class="field-help">{call.condition}</p>}
      <div class="checks">
        <div class="chk"><span class="ic" aria-hidden="true">✓</span>Simulation succeeded at block {call.block}</div>
        {call.calls > 1 && <div class="chk"><span class="ic" aria-hidden="true">✓</span>{call.calls} wallet calls in one batch</div>}
      </div>
    </div>
    <div class="rc-f"><div class="rc-acts">
      <Button disabled={busy} onClick={onDiscard}>Discard draft</Button>
      <HoldButton label="Hold to confirm" disabled={busy} onConfirm={onApprove} />
    </div><p class="note">Approving simulates it again. Your wallet approves the final transaction.</p></div>
  </section>;
}
