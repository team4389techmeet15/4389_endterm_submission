import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, type ChainTransaction } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import { Button } from "./Button";
import { copyText } from "./copy";
import type { ContactActivityRow } from "./contactActivity";

// Reads a selected transaction without invoking a model or requesting a signature.
export function ContactTransaction({ row, onClose }: { row: ContactActivityRow; onClose: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [details, setDetails] = useState<ChainTransaction[] | null>(null);
  const [error, setError] = useState("");
  useEffect(() => {
    const previous = document.activeElement as HTMLElement | null;
    const modal = dialog.current;
    modal?.showModal();
    let live = true;
    if (row.hash) desktopAPI.explainChainTransaction({ hash: row.hash }).then((r) => {
      if (live) setDetails(r.transactions);
    }).catch((err) => { if (live) setError(describeThrown(err).title); });
    return () => { live = false; modal?.close(); previous?.focus({ preventScroll: true }); };
  }, [row.hash]);
  return <dialog ref={dialog} class="rmodal open receipt-modal" aria-labelledby="contact-transaction-title" onCancel={(e) => { e.preventDefault(); onClose(); }} onClick={(e) => { if (e.target === e.currentTarget) onClose(); }}>
    <div class="rm-in rp-box receipt-dialog"><Button sm class="rm-x" aria-label="Close transaction" onClick={onClose}>Close</Button>
      <h2 id="contact-transaction-title">Transaction details</h2><p class="field-help">{row.incoming ? "Received" : "Sent"} · {row.amount} {row.asset}</p>
      <dl class="receipt-facts"><div><dt>Transaction</dt><dd class="mono">{row.hash}</dd></div><div><dt>Recorded status</dt><dd>{row.state}</dd></div></dl>
      {error ? <p class="gerr" role="alert">{error}</p> : details === null ? <p class="field-help" role="status">Reading transaction…</p> : details.length ? details.map((detail, i) => <dl class="receipt-facts" key={i}><div><dt>From</dt><dd class="mono">{detail.from}</dd></div><div><dt>To</dt><dd class="mono">{detail.to}</dd></div><div><dt>Amount</dt><dd>{detail.amount} {detail.asset}</dd></div><div><dt>Status</dt><dd>{detail.status}</dd></div><div><dt>Block</dt><dd>{detail.block}</dd></div></dl>) : <p class="field-help">No additional transaction details were returned.</p>}
      {row.hash && <Button onClick={() => void copyText(row.hash!, "Transaction hash copied")}>Copy transaction hash</Button>}
    </div>
  </dialog>;
}
