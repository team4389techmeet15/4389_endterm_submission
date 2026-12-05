import assert from "node:assert/strict";
import test from "node:test";
import { build } from "esbuild";

// Bundle the pure helpers of the Trace tab alone, without a browser.
const { outputFiles } = await build({
  entryPoints: ["src/lib/trace.ts"],
  platform: "node",
  format: "esm",
  bundle: true,
  write: false,
});
const trace = await import("data:text/javascript;base64," + Buffer.from(outputFiles[0].contents).toString("base64"));

function modelStep(over = {}) {
  return {
    n: 1, kind: "model", t_ms: 0, wall_ms: 1000, outcome: "call", code: "", signal: "",
    model_step: {
      ttft_ms: 250, retry_count: 0, finish_reason: "tool_calls", prompt_tokens: 1200, output_tokens: 40, cache_read_tokens: null,
      request_bytes: 9000, prefix_reused_bytes: null, prefix_break_index: null, prefix_break_reason: "", calls: [],
    },
    ...over,
  };
}

function toolStep(over = {}, tool = {}) {
  return {
    n: 2, kind: "tool", t_ms: 1000, wall_ms: 500, outcome: "ok", code: "", signal: "",
    tool_step: {
      tool: "chain_get_balance", args_shape: { not_an_object: false, keys: { account: "handle:MY_WALLET" }, unknown_keys: 0 },
      result: { status: "ok", code: "", retry: "", data_bytes: 80, field: "", problem: "" }, policy: null,
      rpc_ms: 200, sim_ms: null, ens_ms: null, web_ms: null, detector_ms: null, ...tool,
    },
    ...over,
  };
}

function turnTrace(over = {}) {
  return {
    schema_version: 1, kind: "turn_trace", content: "model_view",
    turn: { id: "turn_1", wall_ms: 2000, privacy_mode: "local_standard", profile_name: "local_native", diagnostics: true },
    config: { config_hash: "ab".repeat(32), model_id: "qwen", wire: "native", verified: true, tools: 11 },
    totals: { prompt_tokens: 12345, output_tokens: 67, cache_read_tokens: 2048, prefix_reuse_ratio: 0.4685 },
    steps: [modelStep(), toolStep()],
    egress: [],
    ...over,
  };
}

test("durations, counts and percentages read as text, and null reads as not recorded", () => {
  assert.equal(trace.formatMs(640), "640 ms");
  assert.equal(trace.formatMs(0), "0 ms");
  assert.equal(trace.formatMs(4720), "4.72 s");
  assert.equal(trace.formatMs(null), "not recorded");
  assert.equal(trace.formatCount(1234567), "1,234,567");
  assert.equal(trace.formatCount(999), "999");
  assert.equal(trace.formatPercent(0.4685), "47%");
  assert.equal(trace.formatPercent(0), "0%");
  assert.equal(trace.formatPercent(null), "not recorded");
  assert.equal(trace.shortConfigHash("ab".repeat(32)), "abababab");
  assert.equal(trace.shortConfigHash(""), "not recorded");
  assert.equal(trace.shortConfigHash("(other)"), "(other)");
});

test("the header lists each fact in order and never shows an unknown value as 0", () => {
  assert.deepEqual(trace.headerFacts(turnTrace()), [
    { label: "Model", value: "qwen" },
    { label: "Profile", value: "local_native" },
    { label: "Wire", value: "native" },
    { label: "Privacy mode", value: "Local, standard", tone: "local" },
    { label: "Wall time", value: "2.00 s" },
    { label: "Tokens", value: "12,345 in, 67 out" },
    { label: "Prefix reuse", value: "47%" },
    { label: "Cached tokens", value: "2,048" },
    { label: "Config", value: "abababab" },
  ]);
  const unknown = turnTrace({
    turn: { id: "turn_1", wall_ms: null, privacy_mode: "", profile_name: "", diagnostics: true },
    config: { config_hash: "", model_id: "", wire: "", verified: null, tools: null },
    totals: { prompt_tokens: 0, output_tokens: 0, cache_read_tokens: null, prefix_reuse_ratio: null },
  });
  const values = Object.fromEntries(trace.headerFacts(unknown).map((f) => [f.label, f]));
  for (const label of ["Model", "Profile", "Wire", "Privacy mode", "Wall time", "Prefix reuse", "Cached tokens", "Config"]) {
    assert.equal(values[label].value, "not recorded", label);
  }
  assert.equal(values["Privacy mode"].tone, undefined);
  // The kinds of the events a turn carried and of the follow-ups it claimed follow the
  // config, only when the turn has them.
  const facts = trace.headerFacts(turnTrace({ events: ["submitted", "reverted"], follow_ups: ["reverted"] }));
  assert.deepEqual(facts.slice(-2), [
    { label: "Events carried", value: "submitted, reverted" },
    { label: "Follow-ups claimed", value: "reverted" },
  ]);
  assert.equal(trace.headerFacts(turnTrace({ events: [] })).length, 9);
  assert.deepEqual(trace.privacyModeLabel("hosted_strict"), { label: "Hosted, strict", tone: "hosted" });
  assert.deepEqual(trace.privacyModeLabel("(other)"), { label: "(other)", tone: "neutral" });
});

test("diagnosisBadge returns null for clean turns and summarizes issues with step and recovery", () => {
  assert.equal(trace.diagnosisBadge(undefined), null);
  assert.equal(trace.diagnosisBadge({ class: "none", first_failure_step: null, recovery: "", signals: [] }), null);
  assert.deepEqual(
    trace.diagnosisBadge({ class: "model", first_failure_step: 2, recovery: "recovered", signals: [] }),
    { label: "Diagnosis: model issue (first at step 2, recovered)", tone: "warning" },
  );
  assert.deepEqual(
    trace.diagnosisBadge({ class: "harness", first_failure_step: 3, recovery: "stalled", signals: [] }),
    { label: "Diagnosis: harness issue (first at step 3, stalled)", tone: "danger" },
  );
  assert.deepEqual(
    trace.diagnosisBadge({ class: "policy", first_failure_step: 4, recovery: "", signals: [] }),
    { label: "Diagnosis: policy refusal (first at step 4)", tone: "warning" },
  );
  assert.deepEqual(
    trace.diagnosisBadge({ class: "user", first_failure_step: null, recovery: "", signals: [] }),
    { label: "Diagnosis: user stopped or declined", tone: "neutral" },
  );
});

test("raw values count what reached a party not known to be on this computer", () => {
  const group = (cls, raw) => ({ purpose: "model", class: cls, attempts: 1, request_bytes: 10, outcomes: { ok: 1 }, raw_value_count: raw });
  assert.equal(trace.rawValueTotal([]), null);
  assert.equal(trace.rawValueTotal([{ ...group("remote", null), purpose: "rpc" }]), null);
  assert.equal(trace.rawValueTotal([group("remote", 0)]), 0);
  assert.equal(trace.rawValueTotal([group("local", 3)]), 0);
  assert.equal(trace.rawValueTotal([group("remote", 2), group("forwarding", 1), group("local", 5)]), 3);
  assert.equal(trace.rawValueTotal([group("unknown", 1)]), 1);
});

test("each step has one status from a closed list", () => {
  const cases = {
    reply: "ok", call: "ok", ok: "ok", denied: "denied", declined: "declined", not_run: "not_run", stopped: "stopped",
    awaiting_user: "awaiting_user", error: "error", malformed: "error", empty: "error", "(other)": "error",
  };
  for (const [outcome, status] of Object.entries(cases)) {
    assert.equal(trace.stepStatus(modelStep({ outcome })), status, outcome);
  }
  assert.deepEqual(trace.statusBadge("not_run"), { label: "not run", tone: "neutral" });
  assert.deepEqual(trace.statusBadge("denied"), { label: "denied", tone: "warning" });
  // A question that the call opened is a step that asked the user, not a failure.
  assert.deepEqual(trace.statusBadge(trace.stepStatus(toolStep({ outcome: "awaiting_user" }))), { label: "asked you", tone: "neutral" });
  assert.equal(trace.stepLabel(toolStep()), "chain_get_balance");
  assert.equal(trace.stepLabel(modelStep()), "model");
});

test("a model step is marked for a retry and for an answer cut at the output limit", () => {
  assert.deepEqual(trace.stepMarks(modelStep()), []);
  const retried = modelStep();
  retried.model_step = { ...retried.model_step, retry_count: 1, finish_reason: "length" };
  assert.deepEqual(trace.stepMarks(retried), ["retried", "cut off"]);
  retried.model_step = { ...retried.model_step, retry_count: 3, finish_reason: "stop" };
  assert.deepEqual(trace.stepMarks(retried), ["retried 3 times"]);
  retried.model_step = { ...retried.model_step, retry_count: null };
  assert.deepEqual(trace.stepMarks(retried), []);
  assert.deepEqual(trace.stepMarks(toolStep()), []);
});

test("bars share one time scale as percentages of the turn", () => {
  const t = turnTrace();
  assert.equal(trace.timeScale(t), 2000);
  assert.deepEqual(trace.barOf(t.steps[0], 2000), { left: 0, width: 50 });
  assert.deepEqual(trace.barOf(t.steps[1], 2000), { left: 50, width: 25 });
  // A turn that did not finish scales to the end of its last step.
  assert.equal(trace.timeScale(turnTrace({ turn: { ...t.turn, wall_ms: null } })), 1500);
  // A step past the scale is clamped, and an unknown wall time draws no width.
  assert.deepEqual(trace.barOf(toolStep({ t_ms: 1800, wall_ms: 900 }), 2000), { left: 90, width: 10 });
  assert.deepEqual(trace.barOf(toolStep({ wall_ms: null }), 2000), { left: 50, width: 0 });
  assert.deepEqual(trace.barOf(toolStep(), 0), { left: 0, width: 0 });
  assert.equal(trace.partOf(250, 1000), 25);
  assert.equal(trace.partOf(null, 1000), null);
  assert.equal(trace.partOf(250, null), null);
  assert.equal(trace.partOf(250, 0), null);
  assert.equal(trace.partOf(1500, 1000), 100);
});

test("an opened tool row describes the argument shape, the result and the request time", () => {
  assert.equal(trace.argsShapeLine({ not_an_object: false, keys: { assets: "array(1)", account: "handle:MY_WALLET" }, unknown_keys: 2 }),
    "Arguments: account handle:MY_WALLET, assets array(1), 2 keys the schema does not define");
  assert.equal(trace.argsShapeLine({ not_an_object: true, keys: {}, unknown_keys: 0 }), "Arguments: not a JSON object");
  assert.equal(trace.argsShapeLine({ not_an_object: false, keys: {}, unknown_keys: 0 }), "Arguments: none");
  assert.equal(trace.resultLine({ status: "error", code: "invalid_arguments", retry: "fix_arguments", data_bytes: 127, field: "account", problem: "does not match pattern" }),
    "Result: error, code invalid_arguments, field account (does not match pattern)");
  assert.equal(trace.resultLine({ status: "ok", code: "", retry: "", data_bytes: 80, field: "", problem: "" }), "Result: ok");
  assert.equal(trace.resultLine(null), "Result: not recorded");
  assert.equal(trace.phaseLine(toolStep({}, { sim_ms: 780 }).tool_step), "Time in requests: RPC 200 ms, simulation 780 ms");
  assert.equal(trace.phaseLine(toolStep({}, { rpc_ms: 0 }).tool_step), "");
});

test("an opened model row describes the first byte, tokens, prefix and calls", () => {
  const m = {
    ...modelStep().model_step, retry_count: 1, prefix_reused_bytes: 0, prefix_break_index: 0, prefix_break_reason: "config_changed",
    calls: [{ tool: "web_search", args_shape: { not_an_object: false, keys: { query: "string(37)" }, unknown_keys: 0 } }],
  };
  assert.deepEqual(trace.modelStepLines(m), [
    "First byte: after 250 ms",
    "Retried 1 time before the first byte",
    "Finish reason: tool_calls",
    "Tokens: 1,200 in, 40 out, cached not recorded",
    "Request: 9,000 bytes, 0 reused from the request before",
    "Prefix broke at the system prompt or the tool list: the configuration changed since the turn before",
    "Call web_search. Arguments: query string(37)",
  ]);
  const plain = { ...modelStep().model_step, ttft_ms: null, request_bytes: null, prefix_break_index: 4 };
  assert.deepEqual(trace.modelStepLines(plain), [
    "First byte: not recorded",
    "Finish reason: tool_calls",
    "Tokens: 1,200 in, 40 out, cached not recorded",
    "Prefix broke at history message 4: no expected reason",
  ]);
});
