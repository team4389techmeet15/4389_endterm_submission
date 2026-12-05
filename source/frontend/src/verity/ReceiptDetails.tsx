import { useLayoutEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type PaymentReceipt } from "../bridge/api";
import { chainName, formatWeiETH, formatWeiGwei } from "../lib/format";
import { describeThrown } from "../lib/errors";
import { outcomeLabel, toast } from "../state/app";
import { Checkbox } from "../ui/controls";
import { Button } from "./Button";
import { copyText } from "./copy";

// Builds a shareable receipt from tracked chain data. The local private note is added only
// when the user ticks the box for it.
export function receiptText(receipt: PaymentReceipt, includePrivateNote = false): string {
  return [
    "Verity payment receipt",
    `Network: ${chainName(receipt.chainId)} (${receipt.chainId})`,
    `Status: ${receipt.status}`,
    `Transaction: ${receipt.txHash}`,
    `Review: ${receipt.reviewId}`,
    ...(receipt.details ? [`From: ${receipt.details.from}`, ...receipt.details.legs.map((leg) => `${leg.amount} ${leg.asset} to ${leg.to}`)] : []),
    ...(receipt.blockNumber ? [`Block: ${receipt.blockNumber}`] : []),
    ...(receipt.confirmations !== undefined ? [`Confirmations: ${receipt.confirmations}`] : []),
    `Actual fee: ${receipt.actualFeeWei} wei`,
    `Quoted maximum fee per gas: ${receipt.quotedFeeCapWei} wei`,
    `Signed maximum fee per gas: ${receipt.signedFeeCapWei} wei`,
    ...(receipt.feeEdited ? ["Fee changed in wallet"] : []),
    ...(receipt.outcome ? [`Outcome: ${outcomeLabel(receipt.outcome) || receipt.outcome}`] : []),
    ...(receipt.replacedBy ? [`Replacement: ${receipt.replacedBy}`] : []),
    ...receipt.logFindings,
    ...(includePrivateNote && receipt.privateNote ? [`Private note: ${receipt.privateNote}`] : []),
  ].join("\n");
}

// Opens a verified Sepolia hash through the native external-link confirmation.
export async function openPaymentExplorer(chainId: number, txHash: string): Promise<void> {
  if (chainId !== 11155111 || !/^0x[0-9a-fA-F]{64}$/.test(txHash)) return;
  try { await desktopAPI.openExternalLink({ url: `https://sepolia.etherscan.io/tx/${txHash}` }); }
  catch (err) { toast(describeThrown(err).title, "error"); }
}

// Shows a keyboard-accessible receipt without treating a failed transaction as a payment.
export function ReceiptDialog({ receipt, onClose }: { receipt: PaymentReceipt; onClose: () => void }) {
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
  const [includeNote, setIncludeNote] = useState(false);
  const explorer = receipt.chainId === 11155111 && /^0x[0-9a-fA-F]{64}$/.test(receipt.txHash)
    ? `https://sepolia.etherscan.io/tx/${receipt.txHash}` : null;


  return (
    <dialog class="rmodal open receipt-modal" ref={dialog} aria-labelledby="receipt-title" onKeyDown={(e) => { if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); onClose(); } }} onCancel={(e) => { e.preventDefault(); onClose(); }}
      onClick={(e) => { if (e.target === e.currentTarget) onClose(); }}>
      <div class="rm-in rp-box receipt-dialog">
        <Button sm class="rm-x" aria-label="Close receipt" onClick={onClose}>Close</Button>
        <h2 id="receipt-title">Payment receipt</h2>
        <p class="field-help">{receipt.status} · {chainName(receipt.chainId)}</p>
        <dl class="receipt-facts">
          <div><dt>Transaction</dt><dd class="mono">{receipt.txHash}</dd></div>
          <div><dt>Review</dt><dd class="mono">{receipt.reviewId}</dd></div>
          <div><dt>Actual fee</dt><dd>{formatWeiETH(receipt.actualFeeWei)} ({receipt.actualFeeWei} wei)</dd></div>
          <div><dt>Quoted max fee/gas</dt><dd>{formatWeiGwei(receipt.quotedFeeCapWei)}</dd></div>
          <div><dt>Signed max fee/gas</dt><dd>{formatWeiGwei(receipt.signedFeeCapWei)}</dd></div>
          {receipt.feeEdited && <div><dt>Fee change</dt><dd>Fee changed in wallet</dd></div>}
          {receipt.outcome && <div><dt>Outcome</dt><dd>{outcomeLabel(receipt.outcome) || receipt.outcome}</dd></div>}
          {receipt.replacedBy && <div><dt>Replacement</dt><dd class="mono">{receipt.replacedBy}</dd></div>}
        </dl>
        {receipt.logFindings.map((finding) => <p class="field-help" key={finding}>{finding}</p>)}
        {receipt.privateNote && <p class="field-help">Private note (local only): {receipt.privateNote}</p>}
        {receipt.privateNote && <Checkbox label="Include private note in the downloaded and copied receipt" checked={includeNote} onChange={setIncludeNote} />}
        <div class="receipt-actions">
          <DownloadReceiptButton receipt={receipt} includePrivateNote={includeNote && !!receipt.privateNote} />
          <Button variant="pri" onClick={() => void copyText(receiptText(receipt, includeNote), "Receipt copied")}>Copy receipt</Button>
          {explorer && <Button onClick={() => void openPaymentExplorer(receipt.chainId, receipt.txHash)}>View on explorer</Button>}
        </div>
        {receipt.privateNote && !includeNote && <p class="field-help">Private notes are excluded from the downloaded and copied receipt.</p>}
      </div>
    </dialog>
  );
}

// Opens the receipt for a tracked payment in the wallet activity list.
export function ReceiptDetails({ receipt, label = "View receipt" }: { receipt: PaymentReceipt; label?: string }) {
  const [open, setOpen] = useState(false);
  return <><Button sm onClick={() => setOpen(true)}>{label}</Button>{open && <ReceiptDialog receipt={receipt} onClose={() => setOpen(false)} />}</>;
}

// Requests a native PDF save from the stored receipt ID. The core adds the stored private note
// only when includePrivateNote is set.
export function DownloadReceiptButton({ receipt, includePrivateNote = false }: { receipt: PaymentReceipt; includePrivateNote?: boolean }) {
  const [busy, setBusy] = useState(false);
  async function download(): Promise<void> {
    if (busy) return;
    setBusy(true);
    try {
      const result = await desktopAPI.downloadPaymentReceipt({ id: receipt.reviewId, ...(includePrivateNote ? { includePrivateNote: true } : {}) });
      if (result.openedInPreview) toast("Receipt opened in Preview. Use File > Save to keep a copy.");
      else if (result.saved) toast("Receipt saved");
    } catch (err) { toast(describeThrown(err).title, "error"); }
    finally { setBusy(false); }
  }
  return <Button busy={busy} onClick={() => void download()}>
    <svg width="15" height="15" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="M8 2v8m-3-3 3 3 3-3M3 11v3h10v-3" /></svg>
    {busy ? "Saving receipt…" : "Download receipt"}
  </Button>;
}
