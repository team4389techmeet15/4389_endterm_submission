import type { ComponentChildren } from "preact";
import { useState } from "preact/hooks";
import type { TraceModelView, TraceStep, TurnTrace, TurnTraceResponse } from "../bridge/api";
import {
  NOT_RECORDED, argsShapeLine, barOf, diagnosisBadge, formatMs, headerFacts, modelStepLines, partOf, phaseLine, rawValueTotal, resultLine,
  statusBadge, stepMarks, stepStatus, timeScale,
} from "../lib/trace";
import { Badge, CopyButton } from "../ui/controls";

// The Trace tab of the record of one turn (docs/design/observability-replay.md, Section 6.2).
// Every value is rendered as text. The response holds structural data and what the model
// received for the user message; the typed message comes from the chat state.

export const NO_DIAGNOSTICS_LINE = "No diagnostics were recorded for this turn.";

function Section({ title, children }: { title: string; children: ComponentChildren }) {
  return (
    <div class="record-part">
      <h5 class="record-part-title">{title}</h5>
      {children}
    </div>
  );
}

export function TraceBody({ response, typed }: { response: TurnTraceResponse; typed?: string | undefined }) {
  const { trace, policyLines } = response;
  return (
    <>
      <Header trace={trace} />
      {trace.model_view && <SentToModel view={trace.model_view} typed={typed} />}
      <Steps trace={trace} policyLines={policyLines} />
    </>
  );
}

function Header({ trace }: { trace: TurnTrace }) {
  const canCopy = typeof navigator !== "undefined" && !!navigator.clipboard?.writeText;
  const raw = rawValueTotal(trace.egress);
  const diag = diagnosisBadge(trace.diagnosis);
  return (
    <div class="record-part">
      <p class="trace-turn">
        <span>Turn <span class="mono">{trace.turn.id}</span></span>
        {canCopy && <CopyButton text={trace.turn.id} label="Copy turn ID" />}
      </p>
      {diag && <p><Badge tone={diag.tone}>{diag.label}</Badge></p>}
      {!trace.turn.diagnostics ? (
        <p class="field-help">{NO_DIAGNOSTICS_LINE}</p>
      ) : (
        <>
          <dl class="trace-facts">
            {headerFacts(trace).map((f) => (
              <div key={f.label}>
                <dt>{f.label}</dt>
                <dd class={f.label === "Config" ? "mono" : undefined}>{f.tone ? <Badge tone={f.tone}>{f.value}</Badge> : f.value}</dd>
              </div>
            ))}
          </dl>
          <p>
            {raw !== null && raw > 0
              ? <Badge tone="warning">Raw values sent to a remote party: {raw}</Badge>
              : `Raw values sent to a remote party: ${raw === null ? NOT_RECORDED : 0}`}
          </p>
        </>
      )}
    </div>
  );
}

function SentToModel({ view, typed }: { view: TraceModelView; typed: string | undefined }) {
  const received = (
    <div class="trace-text">
      <p class="trace-label">The model received</p>
      <pre class="record-pre">{view.user_text}</pre>
      {view.environment && <pre class="record-pre mono">{view.environment}</pre>}
    </div>
  );
  return (
    <Section title="Sent to the model">
      {typed === undefined ? received : (
        <div class="trace-compare">
          <div class="trace-text">
            <p class="trace-label">You typed</p>
            <pre class="record-pre">{typed}</pre>
          </div>
          {received}
        </div>
      )}
    </Section>
  );
}

function Steps({ trace, policyLines }: { trace: TurnTrace; policyLines: Record<string, string[]> }) {
  const scale = timeScale(trace);
  return (
    <Section title="Steps">
      {trace.steps.length === 0 ? <p class="field-help">No steps were recorded for this turn.</p> : (
        <>
          <div class="trace-row trace-axis" aria-hidden="true">
            <span />
            <span />
            <span class="trace-axis-scale"><span>0</span><span>{scale > 0 ? formatMs(scale) : ""}</span></span>
            <span />
            <span />
          </div>
          <ol class="trace-steps">
            {trace.steps.map((s) => <StepRow key={s.n} step={s} scale={scale} lines={policyLines[String(s.n)]} />)}
          </ol>
          <p class="field-help trace-legend">
            <span class="trace-key is-wait" /> waiting for the first byte <span class="trace-key is-run" /> model answering{" "}
            <span class="trace-key is-rpc" /> RPC <span class="trace-key is-sim" /> simulation
          </p>
        </>
      )}
    </Section>
  );
}

function Bar({ step, scale }: { step: TraceStep; scale: number }) {
  const bar = barOf(step, scale);
  const style = { left: `${bar.left}%`, width: `${bar.width}%` };
  if (step.model_step) {
    const wait = partOf(step.model_step.ttft_ms, step.wall_ms);
    return (
      <span class="trace-bar is-model" style={style}>
        {wait !== null && <span class="trace-seg is-wait" style={{ width: `${wait}%` }} />}
        <span class="trace-seg is-run" />
      </span>
    );
  }
  if (step.tool_step) {
    const rpc = partOf(step.tool_step.rpc_ms, step.wall_ms);
    const sim = partOf(step.tool_step.sim_ms, step.wall_ms);
    return (
      <span class="trace-bar is-tool" style={style}>
        {rpc !== null && rpc > 0 && <span class="trace-mark-rpc" style={{ width: `${rpc}%` }} />}
        {sim !== null && sim > 0 && <span class="trace-mark-sim" style={{ width: `${sim}%` }} />}
      </span>
    );
  }
  return <span class="trace-bar" style={style} />;
}

function StepRow({ step, scale, lines }: { step: TraceStep; scale: number; lines: string[] | undefined }) {
  const [open, setOpen] = useState(false);
  const status = statusBadge(stepStatus(step));
  const marks = stepMarks(step);
  const tool = step.tool_step;
  const summary = (
    <>
      <span class="trace-n">{step.n}</span>
      <span class="trace-name" title={tool?.tool}>
        {step.kind}{tool && <> <span class="mono">{tool.tool}</span></>}
      </span>
      <span class="trace-track" aria-hidden="true"><Bar step={step} scale={scale} /></span>
      <span class="trace-ms">{formatMs(step.wall_ms)}</span>
      <span class="trace-status">
        <Badge tone={status.tone}>{status.label}</Badge>
        {marks.map((m) => <span class="trace-mark" key={m}>{m}</span>)}
        {step.signal && <span class="visually-hidden">, diagnosis signal: {step.signal}</span>}
      </span>
    </>
  );
  const rowClass = `trace-step${step.signal ? " has-signal" : ""}`;
  if (!step.model_step && !tool) {
    return <li class={rowClass}><div class="trace-row">{summary}</div></li>;
  }
  return (
    <li class={rowClass}>
      <button type="button" class="trace-row" aria-expanded={open ? "true" : "false"} onClick={() => setOpen((v) => !v)}>
        {summary}
      </button>
      {open && (
        <div class="trace-detail">
          {tool && (lines && lines.length > 0
            ? <ul class="record-lines">{lines.map((line, i) => <li key={i}>{line}</li>)}</ul>
            : <p class="field-help">No policy trace was recorded for this call.</p>)}
          <ul class="trace-facts-list">
            {tool && <li>{argsShapeLine(tool.args_shape)}</li>}
            {tool && <li>{resultLine(tool.result)}</li>}
            {tool && phaseLine(tool) && <li>{phaseLine(tool)}</li>}
            {step.model_step && modelStepLines(step.model_step).map((line, i) => <li key={i}>{line}</li>)}
            {step.code && !tool && <li>Code: {step.code}</li>}
            {step.signal && <li>Diagnosis signal: {step.signal}</li>}
          </ul>
        </div>
      )}
    </li>
  );
}
