import type { DocumentFieldView, DocumentLineView, DocumentPageView, DocumentView } from "../bridge/api";
import { useStore } from "../lib/store";
import { closeDocument, openDocument, removeDocument, store } from "../state/app";
import { Button } from "../ui/controls";
import { IconClose, IconDocument, IconWarning } from "../ui/icons";

function sizeLabel(bytes: number): string {
  if (bytes >= 1 << 20) {
    return `${(bytes / (1 << 20)).toFixed(1)} MB`;
  }
  return `${Math.max(1, Math.round(bytes / 1024))} KB`;
}

/** One attached document as a chip. Pending chips can be removed before sending. */
export function DocumentChip({ doc, removable }: { doc: DocumentView; removable: boolean }) {
  const read = doc.state === "read";
  const pages =
    doc.kind === "image"
      ? "photo"
      : doc.kind === "text"
        ? "text"
        : read
          ? `${doc.pages} page${doc.pages === 1 ? "" : "s"}`
          : "PDF";
  const issues = read ? doc.conflicts + doc.fieldProblems : doc.state === "failed" ? 1 : 0;
  return (
    <span class={`doc-chip${issues > 0 ? " has-conflict" : ""}`}>
      <button
        type="button"
        class="doc-chip-open"
        disabled={!read}
        onClick={() => void openDocument(doc.id)}
        aria-label={read ? `Show what was read from ${doc.name}` : doc.name}
      >
        <IconDocument size={14} />
        <span class="doc-chip-name">{doc.name}</span>
        <span class="doc-chip-meta">
          {pages} · {sizeLabel(doc.sizeBytes)}
          {doc.state === "reading" && " · reading…"}
          {doc.state === "failed" && " · not read"}
        </span>
        {issues > 0 && (
          <span class="doc-chip-flag" title="Some numbers or invoice fields did not check out">
            <IconWarning size={12} /> {issues}
          </span>
        )}
      </button>
      {removable && (
        <button
          type="button"
          class="doc-chip-remove"
          onClick={() => void removeDocument(doc)}
          aria-label={`Remove ${doc.name}`}
        >
          <IconClose size={12} />
        </button>
      )}
    </span>
  );
}

function Lines({ lines, empty }: { lines: DocumentLineView[]; empty: string }) {
  if (lines.length === 0) {
    return <p class="doc-empty">{empty}</p>;
  }
  return (
    <ol class="doc-lines">
      {lines.map((l, i) => (
        <li key={i} class={l.confidence < 0.6 ? "is-low" : undefined} title={`confidence ${l.confidence.toFixed(2)}`}>
          {l.text}
        </li>
      ))}
    </ol>
  );
}

const kindNames: Record<string, string> = {
  address: "Address",
  tx_hash: "Transaction hash",
  ens: "ENS name",
  token_amount: "Amount",
  chain_id: "Chain ID",
  date: "Date",
};

const statusNames: Record<DocumentFieldView["status"], string> = {
  resolved: "Resolved",
  unconfirmed: "Not confirmed",
  unresolved: "Not readable",
};

function fieldLabel(f: DocumentFieldView): string {
  return [kindNames[f.kind] ?? f.kind, f.token ? `(${f.token})` : ""].filter(Boolean).join(" ");
}

function Fields({ fields }: { fields: DocumentFieldView[] }) {
  if (fields.length === 0) {
    return null;
  }
  return (
    <table class="doc-fields">
      <thead>
        <tr>
          <th scope="col">Value</th>
          <th scope="col">Result</th>
          <th scope="col">Readings</th>
        </tr>
      </thead>
      <tbody>
        {fields.map((f, i) => (
          <tr key={i} class={`is-${f.status}`}>
            <th scope="row">{fieldLabel(f)}</th>
            <td>
              <strong>{statusNames[f.status]}</strong>
              {f.value && <div class="doc-mono">{f.value}</div>}
              <div class="doc-field-evidence">{f.evidence}</div>
              {f.note && <div class="doc-field-problem">{f.note}</div>}
            </td>
            <td>
              <ul class="doc-field-readings">
                {f.readings.map((r, k) => (
                  <li key={k}>
                    <span class="doc-field-source">{r.source}</span> <span class="doc-mono">{r.raw}</span>
                    {r.problem && <span class="doc-field-problem"> ({r.problem})</span>}
                  </li>
                ))}
              </ul>
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function Page({ page, kind }: { page: DocumentPageView; kind: DocumentView["kind"] }) {
  return (
    <section class="doc-page" aria-label={`Page ${page.number}`}>
      <h3>Page {page.number}</h3>
      {page.conflicts.length > 0 && (
        <ul class="doc-conflicts" role="alert">
          {page.conflicts.map((c, i) => (
            <li key={i}>
              <IconWarning size={12} /> The text layer says <strong>{c.textLayer}</strong>, OCR of the page reads{" "}
              <strong>{c.ocr}</strong>.
            </li>
          ))}
        </ul>
      )}
      <Fields fields={page.fields} />
      <div class="doc-readings">
        <div>
          <h4>Text layer</h4>
          <Lines lines={page.textLayer} empty={kind === "image" ? "A photo has no text layer." : "No embedded text."} />
        </div>
        <div>
          <h4>OCR of the page</h4>
          <Lines
            lines={page.ocr}
            empty={
              kind === "text"
                ? "Not needed: plain UTF-8 text file."
                : kind === "pdf"
                  ? "Not needed: this page holds only plain text."
                  : "OCR found no text."
            }
          />
        </div>
      </div>
    </section>
  );
}

/** Asks for a better-quality copy of a document whose values stayed unsettled after every re-read. */
export function ClearerCopyNotice({ doc }: { doc: DocumentView }) {
  if (!(doc.state === "read" && doc.needsClearerCopy) && doc.state !== "failed") {
    return null;
  }
  return (
    <p class="doc-clearer" role="alert">
      <IconWarning size={12} /> Upload <strong>{doc.name}</strong> with better quality.
    </p>
  );
}

/** The readings of one document, side by side, with the numbers they disagree on. */
export function DocumentPanel() {
  const detail = useStore(store, (s) => s.openDocument);
  if (!detail) {
    return null;
  }
  const d = detail.document;
  return (
    <div class="doc-panel-scrim" onClick={() => closeDocument()}>
      <div
        class="doc-panel"
        role="dialog"
        aria-modal="true"
        aria-labelledby="doc-panel-title"
        onClick={(e) => e.stopPropagation()}
        onKeyDown={(e) => {
          if (e.key === "Escape") {
            closeDocument();
          }
        }}
      >
        <header class="doc-panel-head">
          <div>
            <h2 id="doc-panel-title">{d.name}</h2>
            <p class="doc-panel-meta">
              {d.kind.toUpperCase()} · {d.pages} page{d.pages === 1 ? "" : "s"} · {sizeLabel(d.sizeBytes)} · read on this
              device in {(d.readMs / 1000).toFixed(1)} s
              {d.rereads > 0 ? ` · ${d.rereads} page re-read${d.rereads === 1 ? "" : "s"} to settle values` : ""} · sha256{" "}
              {d.sha256Prefix}…
            </p>
          </div>
          <Button size="sm" variant="quiet" icon={<IconClose size={14} />} onClick={() => closeDocument()} aria-label="Close" />
        </header>
        <div class="doc-panel-clearer">
          <ClearerCopyNotice doc={d} />
        </div>
        <p class="doc-panel-note">
          The model sees this text only after privacy screening, as outside evidence. A document never chooses a recipient
          or approves a payment.
        </p>
        <div class="doc-panel-body">
          {detail.pages.map((p) => (
            <Page key={p.number} page={p} kind={d.kind} />
          ))}
        </div>
        <footer class="doc-panel-foot">{d.engine}</footer>
      </div>
    </div>
  );
}
