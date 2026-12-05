import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { desktopAPI, subscribeAppNotices, type ActionRecord, type MandateLine, type MandateRecord, type TurnTraceResponse } from "../bridge/api";
import { describeThrown } from "../lib/errors";
import {
  RECORD_TITLE, callLine, constraintLines, decisionLine, handleLines, linkStatus, matchLine, noSignedLine, partyClass,
  partyFacts, purposeLabel, shortHash, summaryLines, tripwires, turnStepLine, walletLine,
} from "../lib/record";
import { Badge, Button, useFieldId } from "../ui/controls";
import { Banner } from "../ui/feedback";
import { TraceBody } from "./TurnTraceView";

// Everything here is rendered as text. Go builds the sentences; the tool arguments and the
// screened request text are stored data, shown verbatim and never parsed or rendered as markup.

export function RecordButton({ open, onToggle, label = "Record" }: { open: boolean; onToggle: () => void; label?: string }) {
  return (
    <Button size="sm" variant="quiet" aria-expanded={open ? "true" : "false"} onClick={onToggle}>
      {open ? `Hide ${label.toLowerCase()}` : label}
    </Button>
  );
}

// RecordToggle opens the record of one unit of work under its button: a read of a panel,
// or a revoke under its call action.
export function RecordToggle({ scope, label = "Record" }: { scope: string; label?: string }) {
  const [open, setOpen] = useState(false);
  return (
    <div class="msg-record">
      <RecordButton open={open} label={label} onToggle={() => setOpen((value) => !value)} />
      {open && <ActionRecordView scope={scope} />}
    </div>
  );
}

function timeText(ms: number): string {
  return ms > 0 ? new Date(ms).toLocaleString() : "time not recorded";
}

function errorText(err: unknown): string {
  const copy = describeThrown(err);
  return copy.detail ? `${copy.title} ${copy.detail}` : copy.title;
}

type RecordTab = "record" | "trace";
const TABS: { id: RecordTab; label: string }[] = [{ id: "record", label: "Record" }, { id: "trace", label: "Trace" }];

// typed is the user's message as typed, from the chat state, for the Trace tab of a turn.
export function ActionRecordView({ scope, typed }: { scope: string; typed?: string | undefined }) {
  const [record, setRecord] = useState<ActionRecord | null>(null);
  const [error, setError] = useState("");
  const [tab, setTab] = useState<RecordTab>("record");
  const [trace, setTrace] = useState<TurnTraceResponse | null>(null);
  const [traceError, setTraceError] = useState("");
  const generation = useRef(0);
  const traceGeneration = useRef(0);
  const tabRef = useRef<RecordTab>("record");
  // Set once the trace is loaded or loading, so only the first open of the tab loads it.
  const traceWanted = useRef(false);
  const idBase = useFieldId("record");

  async function load() {
    const seq = ++generation.current;
    try {
      const result = await desktopAPI.getActionRecord({ scope });
      if (seq === generation.current) {
        setRecord(result);
        setError("");
      }
    } catch (err) {
      if (seq === generation.current) {
        setError(errorText(err));
      }
    }
  }

  async function loadTrace() {
    traceWanted.current = true;
    const seq = ++traceGeneration.current;
    try {
      const result = await desktopAPI.getTurnTrace({ turnId: scope });
      if (seq === traceGeneration.current) {
        setTrace(result);
        setTraceError("");
      }
    } catch (err) {
      if (seq === traceGeneration.current) {
        setTraceError(errorText(err));
      }
    }
  }

  function selectTab(next: RecordTab) {
    tabRef.current = next;
    setTab(next);
    if (next === "trace" && !traceWanted.current) {
      void loadTrace();
    }
  }

  useEffect(() => {
    tabRef.current = "record";
    traceWanted.current = false;
    setTab("record");
    setTrace(null);
    setTraceError("");
    void load();
    // A turn's end, a wallet answer and a receipt add entries to the record.
    const unsubscribe = subscribeAppNotices((n) => {
      if ((n.kind === "chat.done" && n.payload.turnId === scope) || n.kind === "wallet.result" || n.kind === "payment.receipt") {
        void load();
      }
      // An open Trace tab reloads at the turn's end; a closed one loads again when opened.
      if (n.kind === "chat.done" && n.payload.turnId === scope) {
        if (tabRef.current === "trace") {
          void loadTrace();
        } else {
          traceWanted.current = false;
        }
      }
    });
    return () => { generation.current++; traceGeneration.current++; unsubscribe(); };
  }, [scope]);

  const recordContent = (
    <>
      {error && <p role="alert" class="field-error">{error} <Button size="sm" onClick={() => void load()}>Retry</Button></p>}
      {!record && !error && <p role="status" class="field-help">Loading the record…</p>}
      {record && <RecordBody record={record} />}
    </>
  );

  return (
    <section class="record selectable" aria-label={RECORD_TITLE}>
      <h4 class="record-title">{RECORD_TITLE}</h4>
      {!record?.proposed.turn ? recordContent : (
        <>
          <RecordTabs tab={tab} idBase={idBase} onSelect={selectTab} />
          <div role="tabpanel" id={`${idBase}-panel-record`} aria-labelledby={`${idBase}-tab-record`} class="record-panel" hidden={tab !== "record"}>
            {recordContent}
          </div>
          <div role="tabpanel" id={`${idBase}-panel-trace`} aria-labelledby={`${idBase}-tab-trace`} class="record-panel" hidden={tab !== "trace"}>
            {traceError && <p role="alert" class="field-error">{traceError} <Button size="sm" onClick={() => void loadTrace()}>Retry</Button></p>}
            {tab === "trace" && !trace && !traceError && <p role="status" class="field-help">Loading the trace…</p>}
            {trace && <TraceBody response={trace} typed={typed} />}
          </div>
        </>
      )}
    </section>
  );
}

function RecordTabs({ tab, idBase, onSelect }: { tab: RecordTab; idBase: string; onSelect: (tab: RecordTab) => void }) {
  const refs = useRef<(HTMLButtonElement | null)[]>([]);
  function onKeyDown(e: KeyboardEvent) {
    const i = TABS.findIndex((t) => t.id === tab);
    const moves: Record<string, number> = { ArrowRight: (i + 1) % TABS.length, ArrowLeft: (i + TABS.length - 1) % TABS.length, Home: 0, End: TABS.length - 1 };
    const next = moves[e.key];
    const target = next === undefined ? undefined : TABS[next];
    if (next === undefined || !target) return;
    e.preventDefault();
    onSelect(target.id);
    refs.current[next]?.focus();
  }
  return (
    <div role="tablist" aria-label="Record views" class="record-tabs" onKeyDown={onKeyDown}>
      {TABS.map((t, i) => (
        <button
          key={t.id}
          type="button"
          role="tab"
          id={`${idBase}-tab-${t.id}`}
          class="record-tab"
          aria-selected={tab === t.id ? "true" : "false"}
          aria-controls={`${idBase}-panel-${t.id}`}
          tabIndex={tab === t.id ? 0 : -1}
          ref={(el) => { refs.current[i] = el; }}
          onClick={() => onSelect(t.id)}
        >
          {t.label}
        </button>
      ))}
    </div>
  );
}

function Part({ title, children }: { title: string; children: ComponentChildren }) {
  return (
    <div class="record-part">
      <h5 class="record-part-title">{title}</h5>
      {children}
    </div>
  );
}

function Lines({ lines }: { lines: string[] }) {
  return <ul class="record-lines">{lines.map((line, i) => <li key={i}>{line}</li>)}</ul>;
}

function None({ children }: { children: string }) {
  return <p class="field-help">{children}</p>;
}

function RecordBody({ record }: { record: ActionRecord }) {
  const turn = record.proposed.turn;
  const warnings = record.reachedExternal.flatMap((p) =>
    tripwires(p).filter((t) => t.warn).map((t) => `${purposeLabel(p.purpose)} at ${p.destination}: ${t.label.toLowerCase()} ${t.count}`));
  return (
    <>
      {turn && (
        <Part title="Proposed by the model">
          <p>Turn: {turn.state}{turn.outcomeCode ? `, outcome ${turn.outcomeCode}` : ""}</p>
          {turn.steps.length > 0 && (
            <ol class="record-lines">
              {turn.steps.map((step) => (
                <li key={step.n}>
                  {turnStepLine(step)}
                  {step.argsJson && <pre class="record-pre mono">{step.argsJson}</pre>}
                </li>
              ))}
            </ol>
          )}
        </Part>
      )}

      {record.mandates.map((m, i) => <Mandate key={i} mandate={m} />)}

      {record.handles.length > 0 && (
        <Part title="Handles in this record">
          <p class="field-help">The record stores handles in place of addresses. This list is read from this device only.</p>
          <ul class="record-lines mono">{handleLines(record.handles, record.scope).map((line, i) => <li key={i}>{line}</li>)}</ul>
        </Part>
      )}

      <Part title="Reached outside parties">
        {warnings.length > 0 && (
          <Banner tone="warning" title="A remote party received raw values">
            <Lines lines={warnings} />
          </Banner>
        )}
        {record.reachedExternal.length === 0 && <None>No request left this device for this action.</None>}
        {record.reachedExternal.map((party, i) => {
          const cls = partyClass(party.class);
          return (
            <div class="record-item" key={i}>
              <p>
                {purposeLabel(party.purpose)}{" "}
                <Badge tone={cls.tone}>{cls.label}</Badge>{" "}
                <span class="mono">{party.destination}</span>
              </p>
              <p class="field-help">{partyFacts(party)}</p>
              {summaryLines(party.summary).length > 0 && <Lines lines={summaryLines(party.summary)} />}
              {tripwires(party).length > 0 && (
                <ul class="record-lines">
                  {tripwires(party).map((t) => (
                    <li key={t.label}>
                      {t.label}: {t.count}{" "}
                      {t.warn && <Badge tone="warning">Sent to a remote party</Badge>}
                    </li>
                  ))}
                </ul>
              )}
              <p class="field-help">{party.sees}</p>
            </div>
          );
        })}
      </Part>

      <Part title="Public on chain">
        {record.public.length === 0 ? <None>Nothing is public on chain for this action.</None> : <Lines lines={record.public} />}
      </Part>

      <Part title="Stored on this device">
        <Lines lines={record.storedLocally} />
      </Part>
    </>
  );
}

function DialogLines({ lines }: { lines: MandateLine[] }) {
  return <>{lines.map((line, i) => <p key={i}>{line.text}</p>)}</>;
}

function Mandate({ mandate }: { mandate: MandateRecord }) {
  const status = linkStatus(mandate);
  const match = matchLine(mandate);
  const approved = mandate.approved;
  return (
    <div class="record-mandate">
      {status.ok
        ? <p class="record-link"><Badge tone="success">Linked</Badge> <span class="field-help">{status.text}</span></p>
        : <Banner tone="warning" title="These entries do not link">
            <Lines lines={mandate.problems} />
          </Banner>}

      <Part title="What you asked">
        {mandate.asked.length === 0 && <None>No request entry is stored for this action.</None>}
        {mandate.asked.map((a) => (
          <div class="record-item" key={a.hash}>
            {!a.current && <p class="field-help">Another request in the same batch.</p>}
            {a.entry.text !== undefined && <pre class="record-pre">{a.entry.text}</pre>}
            {a.entry.subject === "grant" && <p>The grant form you filled in.</p>}
            <Lines lines={constraintLines(a.entry.constraints)} />
            <p class="field-help">{timeText(a.entry.atMs)}. Entry <span class="mono">{shortHash(a.hash)}</span></p>
          </div>
        ))}
      </Part>

      <Part title="What you approved">
        {!approved && <None>No approval entry is stored for this action.</None>}
        {approved && (
          <div class="record-item">
            <div class="record-dialog">
              <p class="record-dialog-title">{approved.entry.dialog.title}</p>
              <DialogLines lines={approved.entry.dialog.message} />
              <div class="field-help"><DialogLines lines={approved.entry.dialog.detail} /></div>
            </div>
            <p>{decisionLine(approved.entry.decision)}</p>
            <p class="field-help">{timeText(approved.entry.atMs)}. Entry <span class="mono">{shortHash(approved.hash)}</span>, linked to {approved.entry.binds.length === 1 ? "1 request" : `${approved.entry.binds.length} requests`}</p>
          </div>
        )}
      </Part>

      <Part title="What was signed">
        {mandate.signed.length === 0 && <None>{noSignedLine(mandate)}</None>}
        {mandate.signed.map((s) => (
          <div class="record-item" key={s.hash}>
            {(s.entry.calls ?? []).length > 0 && <Lines lines={(s.entry.calls ?? []).map(callLine)} />}
            <p>{walletLine(s.entry.wallet)}</p>
            {s.entry.payloadHash && <p class="field-help">Payload hash <span class="mono">{s.entry.payloadHash}</span></p>}
            <p class="field-help">{timeText(s.entry.atMs)}. Entry <span class="mono">{shortHash(s.hash)}</span></p>
          </div>
        ))}
        {match && (mandate.differences.length === 0
          ? <p class="field-help">{match}</p>
          : <Banner tone="warning" title={match} />)}
      </Part>
    </div>
  );
}
