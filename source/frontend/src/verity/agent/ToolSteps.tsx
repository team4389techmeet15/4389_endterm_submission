import { useEffect, useRef, useState } from "preact/hooks";
import type { MessageStatus, TurnTraceResponse } from "../../bridge/api";
import { resultLine, stepStatus } from "../../lib/trace";
import { IOk, IWarn } from "../icons";

export interface ToolStep {
  label: string;
  state: "run" | "ok" | "warn";
  ms: number;
  detail?: string;
}

// The tool steps of a finished turn, from its recorded trace: one row for each tool call, with Go's result in .d.
export function stepsFromTrace(response: TurnTraceResponse): ToolStep[] {
  return response.trace.steps.flatMap((s): ToolStep[] =>
    s.tool_step ? [{ label: s.tool_step.tool, state: stepStatus(s) === "ok" ? "ok" : "warn", ms: s.wall_ms ?? 0, detail: resultLine(s.tool_step.result) }] : [],
  );
}

// Builds the step list of one turn from the backend's step labels: a new label closes the one before it, and the time is measured here.
export function useToolSteps(label: string | undefined, status: MessageStatus): ToolStep[] {
  const streaming = status === "streaming";
  const [steps, setSteps] = useState<ToolStep[]>([]);
  const startedAt = useRef(0);

  useEffect(() => {
    const now = performance.now();
    setSteps((list) => {
      const last = list[list.length - 1];
      const closing = last?.state === "run" && (!streaming || !label || label !== last.label);
      const closed: ToolStep[] = closing && last ? [...list.slice(0, -1), { ...last, state: streaming || status === "complete" ? "ok" : "warn", ms: now - startedAt.current }] : list;
      if (!streaming || !label || closed[closed.length - 1]?.label === label) return closed;
      startedAt.current = now;
      return [...closed, { label, state: "run", ms: 0 }];
    });
  }, [label, status]);

  return steps;
}

function StepRow({ step }: { step: ToolStep }) {
  return (
    <div class={`step ${step.state}`}>
      <span class="ic">{step.state === "ok" ? <IOk size={10} /> : step.state === "warn" ? <IWarn size={10} /> : null}</span>
      <span class="l">{step.label}</span>
      <span class="d">{step.detail ?? ""}</span>
    </div>
  );
}

// The reference's paintSteps: the folding "Working" or "Checked N things" box above the reply text.
// lazy marks a finished turn whose steps are read from its trace on first expand; loaded says that read is done.
export function ToolSteps({ steps, folded, onToggle, lazy = false, loaded = true }: { steps: ToolStep[]; folded: boolean; onToggle: () => void; lazy?: boolean; loaded?: boolean }) {
  const running = steps.some((s) => s.state === "run");
  const total = steps.reduce((a, s) => a + s.ms, 0);
  if (steps.length === 0 && !lazy) return null;
  const label = running ? "Working" : !loaded ? "Tool steps" : steps.length === 0 ? "No tool steps recorded" : `Checked ${steps.length} ${steps.length === 1 ? "thing" : "things"}`;
  return (
    <div class={`steps ${folded ? "fold" : ""}`}>
      <button type="button" class="steps-h" onClick={onToggle}>
        <svg class="i" viewBox="0 0 16 16" style={{ width: "14px", height: "14px" }} aria-hidden="true">
          <path d="M2.5 4h7M2.5 8h11M2.5 12h5" />
        </svg>
        <span class={running ? "lbl shim" : "lbl"}>{label}</span>
        <span class="n">{running || !loaded ? "" : `${(total / 1000).toFixed(1)}s`}</span>
        <svg class="i cv" viewBox="0 0 16 16" style={{ width: "12px", height: "12px", strokeWidth: 1.8 }} aria-hidden="true">
          <path d="m4 6 4 4 4-4" />
        </svg>
      </button>
      <div class="steps-b">
        <div class="list">
          {steps.map((s, i) => <StepRow key={i} step={s} />)}
        </div>
      </div>
    </div>
  );
}
