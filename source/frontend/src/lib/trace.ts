// Pure helpers of the Trace tab. They import types only, so test/trace.test.mjs can bundle
// this module alone.
import type { TraceArgsShape, TraceDiagnosis, TraceEgress, TraceModelStep, TraceResult, TraceStep, TraceToolStep, TurnTrace } from "../bridge/api";

export const NOT_RECORDED = "not recorded";

export function formatCount(n: number): string {
  return String(n).replace(/\B(?=(\d{3})+(?!\d))/g, ",");
}

export function formatMs(ms: number | null | undefined): string {
  if (ms === null || ms === undefined) return NOT_RECORDED;
  return ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(2)} s`;
}

export function formatPercent(ratio: number | null): string {
  return ratio === null ? NOT_RECORDED : `${Math.round(ratio * 100)}%`;
}

function orNotRecorded(s: string): string {
  return s === "" ? NOT_RECORDED : s;
}

export function shortConfigHash(hash: string): string {
  return hash.length > 8 ? hash.slice(0, 8) : orNotRecorded(hash);
}

export interface Fact {
  label: string;
  value: string;
  /** Set for a fact the view shows as a badge. */
  tone?: Tone["tone"];
}

export function headerFacts(trace: TurnTrace): Fact[] {
  const t = trace.totals;
  const mode = privacyModeLabel(trace.turn.privacy_mode);
  return [
    { label: "Model", value: orNotRecorded(trace.config.model_id) },
    { label: "Profile", value: orNotRecorded(trace.turn.profile_name) },
    { label: "Wire", value: orNotRecorded(trace.config.wire) },
    { label: "Privacy mode", value: mode.label, ...(trace.turn.privacy_mode ? { tone: mode.tone } : {}) },
    { label: "Wall time", value: formatMs(trace.turn.wall_ms) },
    { label: "Tokens", value: `${formatCount(t.prompt_tokens)} in, ${formatCount(t.output_tokens)} out` },
    { label: "Prefix reuse", value: formatPercent(t.prefix_reuse_ratio) },
    { label: "Cached tokens", value: t.cache_read_tokens === null ? NOT_RECORDED : formatCount(t.cache_read_tokens) },
    { label: "Config", value: shortConfigHash(trace.config.config_hash) },
    ...(trace.events?.length ? [{ label: "Events carried", value: trace.events.join(", ") }] : []),
    ...(trace.follow_ups?.length ? [{ label: "Follow-ups claimed", value: trace.follow_ups.join(", ") }] : []),
  ];
}

export interface Tone {
  label: string;
  tone: "local" | "hosted" | "neutral" | "success" | "warning" | "danger";
}

export function privacyModeLabel(mode: string): Tone {
  switch (mode) {
    case "hosted_strict":
      return { label: "Hosted, strict", tone: "hosted" };
    case "local_standard":
      return { label: "Local, standard", tone: "local" };
    case "local_strict":
      return { label: "Local, strict", tone: "local" };
    case "":
      return { label: NOT_RECORDED, tone: "neutral" };
    default:
      return { label: mode, tone: "neutral" };
  }
}

const diagnosisClassLabels: Record<string, { label: string; tone: Tone["tone"] }> = {
  harness: { label: "harness issue", tone: "danger" },
  provider: { label: "provider error", tone: "warning" },
  model: { label: "model issue", tone: "warning" },
  policy: { label: "policy refusal", tone: "warning" },
  tool: { label: "tool error", tone: "warning" },
  user: { label: "user stopped or declined", tone: "neutral" },
};

const recoveryLabels: Record<string, string> = {
  recovered: "recovered",
  moved_on: "moved on",
  repeated: "repeated",
  stalled: "stalled",
};

// Summary badge for a turn with a diagnosis signal, or null when the turn has no signal.
export function diagnosisBadge(d: TraceDiagnosis | undefined): Tone | null {
  if (!d || !d.class || d.class === "none") return null;
  const info = diagnosisClassLabels[d.class] ?? { label: d.class, tone: "neutral" as const };
  const details: string[] = [];
  if (d.first_failure_step !== null && d.first_failure_step !== undefined) {
    details.push(`first at step ${d.first_failure_step}`);
  }
  if (d.recovery) {
    details.push(recoveryLabels[d.recovery] ?? d.recovery);
  }
  const suffix = details.length > 0 ? ` (${details.join(", ")})` : "";
  return { label: `Diagnosis: ${info.label}${suffix}`, tone: info.tone };
}

// The raw values that model requests carried to a party not known to be on this computer:
// a remote or forwarding destination, or a row whose class was not recorded. Null when the
// journal counted no request of the turn.
export function rawValueTotal(egress: TraceEgress[]): number | null {
  let counted = false;
  let total = 0;
  for (const e of egress) {
    if (e.raw_value_count === null) continue;
    counted = true;
    if (e.class !== "local") total += e.raw_value_count;
  }
  return counted ? total : null;
}

export type StepStatus = "ok" | "error" | "denied" | "declined" | "not_run" | "stopped" | "awaiting_user";

// One status for each step. A model step that replied or called tools is ok; one that the
// engine could not use is an error. A tool step records its result status, or awaiting_user
// for a question that the call opened.
export function stepStatus(step: TraceStep): StepStatus {
  switch (step.outcome) {
    case "reply":
    case "call":
    case "ok":
      return "ok";
    case "denied":
    case "declined":
    case "not_run":
    case "stopped":
    case "awaiting_user":
      return step.outcome;
    default:
      return "error";
  }
}

const statusTones: Record<StepStatus, Tone> = {
  ok: { label: "ok", tone: "success" },
  error: { label: "error", tone: "danger" },
  denied: { label: "denied", tone: "warning" },
  declined: { label: "declined", tone: "neutral" },
  not_run: { label: "not run", tone: "neutral" },
  stopped: { label: "stopped", tone: "neutral" },
  awaiting_user: { label: "asked you", tone: "neutral" },
};

export function statusBadge(status: StepStatus): Tone {
  return statusTones[status];
}

export function stepLabel(step: TraceStep): string {
  return step.tool_step ? step.tool_step.tool : step.kind;
}

// The marks of a model step: a retry before the first byte, and an answer cut at the output limit.
export function stepMarks(step: TraceStep): string[] {
  const m = step.model_step;
  if (!m) return [];
  const marks: string[] = [];
  if (m.retry_count !== null && m.retry_count > 0) marks.push(m.retry_count === 1 ? "retried" : `retried ${m.retry_count} times`);
  if (m.finish_reason === "length") marks.push("cut off");
  return marks;
}

// The common time scale of the step bars: the turn's wall time, or the end of its last step
// when that is later or the turn did not finish.
export function timeScale(trace: TurnTrace): number {
  let scale = trace.turn.wall_ms ?? 0;
  for (const s of trace.steps) scale = Math.max(scale, s.t_ms + (s.wall_ms ?? 0));
  return scale;
}

function clampPercent(v: number): number {
  return Math.min(100, Math.max(0, v));
}

export interface Bar {
  left: number;
  width: number;
}

// The position of a step's bar as percentages of the scale. A step with no wall time has a
// zero width bar at its start.
export function barOf(step: TraceStep, scale: number): Bar {
  if (scale <= 0) return { left: 0, width: 0 };
  const left = clampPercent((step.t_ms / scale) * 100);
  return { left, width: Math.min(100 - left, clampPercent(((step.wall_ms ?? 0) / scale) * 100)) };
}

// A part of a step as a percentage of the step's own wall time, or null when either is unknown.
export function partOf(part: number | null, wall: number | null): number | null {
  if (part === null || wall === null || wall <= 0) return null;
  return clampPercent((part / wall) * 100);
}

export function argsShapeLine(shape: TraceArgsShape): string {
  if (shape.not_an_object) return "Arguments: not a JSON object";
  const keys = Object.keys(shape.keys).sort().map((k) => `${k} ${shape.keys[k]}`);
  if (shape.unknown_keys > 0) keys.push(`${shape.unknown_keys} ${shape.unknown_keys === 1 ? "key" : "keys"} the schema does not define`);
  return keys.length === 0 ? "Arguments: none" : `Arguments: ${keys.join(", ")}`;
}

export function resultLine(result: TraceResult | null): string {
  if (!result) return `Result: ${NOT_RECORDED}`;
  const parts = [result.status || NOT_RECORDED];
  if (result.code) parts.push(`code ${result.code}`);
  if (result.field) parts.push(`field ${result.field}${result.problem ? ` (${result.problem})` : ""}`);
  return `Result: ${parts.join(", ")}`;
}

export function phaseLine(tool: TraceToolStep): string {
  const phases: [string, number | null][] = [
    ["RPC", tool.rpc_ms], ["simulation", tool.sim_ms], ["ENS", tool.ens_ms], ["web", tool.web_ms], ["privacy detector", tool.detector_ms],
  ];
  const parts = phases.filter(([, ms]) => ms !== null && ms > 0).map(([name, ms]) => `${name} ${formatMs(ms)}`);
  return parts.length === 0 ? "" : `Time in requests: ${parts.join(", ")}`;
}

const breakReasons: Record<string, string> = {
  budget_notice: "the budget notice was added",
  tainted_prior: "the turn before was marked as tainted",
  unfinished_prior: "the turn before did not finish",
  config_changed: "the configuration changed since the turn before",
};

export function modelStepLines(m: TraceModelStep): string[] {
  const lines = [`First byte: ${m.ttft_ms === null ? NOT_RECORDED : `after ${formatMs(m.ttft_ms)}`}`];
  if (m.retry_count !== null && m.retry_count > 0) lines.push(`Retried ${m.retry_count === 1 ? "1 time" : `${m.retry_count} times`} before the first byte`);
  lines.push(`Finish reason: ${orNotRecorded(m.finish_reason)}`);
  lines.push(`Tokens: ${formatCount(m.prompt_tokens)} in, ${formatCount(m.output_tokens)} out, ${m.cache_read_tokens === null ? `cached ${NOT_RECORDED}` : `${formatCount(m.cache_read_tokens)} cached`}`);
  if (m.request_bytes !== null) {
    lines.push(`Request: ${formatCount(m.request_bytes)} bytes, ${m.prefix_reused_bytes === null ? `reuse ${NOT_RECORDED}` : `${formatCount(m.prefix_reused_bytes)} reused from the request before`}`);
  }
  if (m.prefix_break_index !== null) {
    const at = m.prefix_break_index === 0 ? "the system prompt or the tool list" : `history message ${m.prefix_break_index}`;
    const why = breakReasons[m.prefix_break_reason] ?? (m.prefix_break_reason || "no expected reason");
    lines.push(`Prefix broke at ${at}: ${why}`);
  }
  for (const c of m.calls) lines.push(`Call ${c.tool}. ${argsShapeLine(c.args_shape)}`);
  return lines;
}
