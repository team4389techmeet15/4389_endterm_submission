// Package fork runs a stored turn again from one of its model steps with one change
// (docs/design/observability-replay.md, Section 7.8).
//
// A fork drives the real turn.Engine from the first step of the turn. Before the fork step
// a scripted step function returns the stored output of each model step, and a stub catalog
// answers each call from the stored results, so the engine rebuilds its flags, counters,
// budgets and call numbers by construction. From the fork step on, the step function asks a
// model through internal/model/openai and internal/egress, under their loopback, TLS, public
// address and journal rules. The engine and the egress journal write to a new scratch
// database; the source database stays open read-only and is never written.
//
// A fork never continues from a state that differs from the record. Each step before the
// fork step must write the stored row and carry the stored budget notice, and, with no change
// to the prompt or the tools, each model step up to the fork step must send the request whose
// digest the source stored.
package fork

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/observe/replay"
	"accesslayer/internal/observe/report"
	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/privacy/secret"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/turntrace"
)

// Codes of a fork that did not run, or that stopped because its state left the record.
const (
	CodeUsage       = "usage"
	CodeNotForkable = "not_forkable"
	CodeRefused     = "endpoint_refused"
	CodeDiverged    = "fork_prefix_diverged"
	CodeFailed      = "fork_failed"
	// CodeInterrupted: the context ended, as on an interrupt. The fork returns through its
	// cleanup, which removes a temporary scratch database.
	CodeInterrupted = "interrupted"
)

// Error is a fork that did not run or did not finish its prefix. Its message names no file
// path, no endpoint and no credential.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func errorf(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Classes of a model endpoint.
const (
	EndpointLoopback = "loopback"
	EndpointRemote   = "remote"
)

// scratchFingerprint is the destination fingerprint of the scratch conversation. A fork has
// no app destination, so its config hash never equals the source's.
const scratchFingerprint = "fork"

// ToolOverride replaces the description or the params of one snapshot tool.
type ToolOverride struct {
	Description *string         `json:"description"`
	Params      json.RawMessage `json:"params"`
}

// Options are one fork. The endpoint and the credential never reach an output or a row.
type Options struct {
	TurnID   string
	FromStep int
	// Endpoint is the base URL of the model; required.
	Endpoint string
	// ModelID, Profile and Wire are empty for the recorded value.
	ModelID string
	Profile string
	Wire    string
	// SystemPrompt is nil for the snapshot's prompt.
	SystemPrompt *string
	Tools        map[string]ToolOverride
	// Mocks answers calls that the source never made, by call key (ParseMockResults).
	Mocks       map[string]turn.Result
	Credential  []byte
	AllowRemote bool
	// ScratchDir keeps the scratch database there; empty uses a directory removed after the
	// fork.
	ScratchDir  string
	WithContent bool
	// FailuresOnly keeps the steps of the comparison that differ or carry a signal, and
	// their model view.
	FailuresOnly bool
	// Overrides are the flag names of the overrides, for the report.
	Overrides []string
}

// Result is a fork that ran.
type Result struct {
	Report report.Fork
	// Trace is the structural trace of the forked turn.
	Trace turntrace.TurnTrace
	// ScratchDB is the path of the kept scratch database, empty when none is kept.
	ScratchDB string
}

// ParseToolDesc reads the --tool-desc file: a JSON object from tool name to a new
// description, new params, or both.
func ParseToolDesc(b []byte) (map[string]ToolOverride, error) {
	bad := errorf(CodeUsage, "the --tool-desc file is not a JSON object from tool names to a description string, a params object, or both")
	var m map[string]ToolOverride
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil || len(m) == 0 {
		return nil, bad
	}
	for _, o := range m {
		var obj map[string]json.RawMessage
		if o.Description == nil && o.Params == nil || o.Params != nil && (json.Unmarshal(o.Params, &obj) != nil || obj == nil) {
			return nil, bad
		}
	}
	return m, nil
}

// ParseMockResults reads the --mock-results file: a JSON object from tool name to an object
// from an argument key to a result. The argument key is the arguments as JSON; any key order
// and spacing names the same call.
func ParseMockResults(b []byte) (map[string]turn.Result, error) {
	var m map[string]map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil || len(m) == 0 {
		return nil, errorf(CodeUsage, "the --mock-results file is not a JSON object from tool names to objects from argument keys to results")
	}
	out := map[string]turn.Result{}
	for tool, byArgs := range m {
		for args, raw := range byArgs {
			res, err := mockResult(raw)
			if err != nil {
				return nil, err
			}
			out[callKey(tool, []byte(args))] = res
		}
	}
	return out, nil
}

func mockResult(raw json.RawMessage) (turn.Result, error) {
	var r struct {
		Status  turn.Status     `json:"status"`
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Retry   turn.Retry      `json:"retry"`
		Data    json.RawMessage `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err := dec.Decode(&r)
	ok := err == nil && slices.Contains([]turn.Status{turn.StatusOK, turn.StatusError, turn.StatusDenied, turn.StatusDeclined}, r.Status) &&
		slices.Contains([]turn.Retry{"", turn.RetryFixArguments, turn.RetryLater, turn.RetryNever}, r.Retry)
	if !ok {
		return turn.Result{}, errorf(CodeUsage, "a result in the --mock-results file needs a status of ok, error, denied or declined, and only the fields status, code, message, retry and data")
	}
	if string(r.Data) == "null" {
		r.Data = nil
	}
	return turn.Result{Status: r.Status, Code: r.Code, Message: r.Message, Retry: r.Retry, Data: r.Data}, nil
}

// callKey names a call by its tool and its arguments in one fixed order, as the engine's
// loop guard does.
func callKey(name string, args []byte) string {
	key := string(args)
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) == nil {
		if canonical, err := json.Marshal(v); err == nil {
			key = string(canonical)
		}
	}
	return name + "\x00" + key
}

// Run forks the turn o.TurnID of src.
func Run(ctx context.Context, src *ostore.Reader, o Options) (Result, error) {
	rows, err := turntrace.Load(ctx, src, o.TurnID)
	if err != nil {
		return Result{}, err
	}
	source := turntrace.Build(rows, turntrace.Options{})
	switch {
	case rows.Diag == nil:
		return Result{}, errorf(CodeNotForkable, "turn %s has no diagnostics, so its inputs are not recorded", rows.Turn.ID)
	case !turn.ReplaysSteps(rows.Turn.State, false):
		return Result{}, errorf(CodeNotForkable, "turn %s did not finish", rows.Turn.ID)
	case source.Config.Verified == nil || !*source.Config.Verified:
		return Result{}, errorf(CodeNotForkable, "the config snapshot of turn %s does not hash to its config hash, so its prompt and catalog are unknown", rows.Turn.ID)
	}
	f := &forker{o: o, from: o.FromStep, srcByN: map[int]store.TurnStep{}, srcDiag: rows.StepDiag, results: map[string]*answers{}, fields: map[string]*fieldAnswers{},
		checkDigest: o.SystemPrompt == nil && len(o.Tools) == 0}
	for _, st := range rows.Steps {
		f.srcByN[st.N] = st
		if isModelStep(st.Kind) {
			f.modelNs = append(f.modelNs, st.N)
		}
	}
	if f.kIndex = slices.Index(f.modelNs, o.FromStep); f.kIndex < 0 {
		ns := make([]string, 0, len(f.modelNs))
		for _, n := range f.modelNs {
			ns = append(ns, strconv.Itoa(n))
		}
		return Result{}, errorf(CodeUsage, "--from-step %d is not a model step of turn %s; its model steps are: %s", o.FromStep, rows.Turn.ID, strings.Join(ns, ", "))
	}

	// The privacy rules hold before any request is built.
	dest, class, err := endpointClass(o.Endpoint)
	if err != nil {
		return Result{}, err
	}
	if class == EndpointRemote {
		mode := rows.Diag.PrivacyMode
		if mode != "hosted_strict" {
			return Result{}, errorf(CodeRefused, "a turn in privacy mode %s forks only to a literal loopback endpoint, 127.0.0.1 or [::1]; no flag lifts this", mode)
		}
		if !o.AllowRemote {
			return Result{}, errorf(CodeRefused, "the turn's conversation was bound to one destination; a fork sends its history to a remote endpoint only with --allow-remote")
		}
	}

	snap := rows.Snapshot
	wire := snap.Wire
	if o.Wire != "" {
		wire = o.Wire
	} else if o.Profile != "" {
		if p, ok := profiles[o.Profile]; ok {
			wire = string(p().Wire)
		}
	}
	prof, err := pickProfile(o.Profile, rows.Diag.ProfileName, wire, class)
	if err != nil {
		return Result{}, err
	}
	modelID := snap.ModelID
	if o.ModelID != "" {
		modelID = o.ModelID
	}
	system := snap.SystemPrompt
	if o.SystemPrompt != nil {
		system = *o.SystemPrompt
	}
	f.indexSource(source, rows.Steps, snap.SpecsJSON)
	cat, err := f.catalog(snap.CatalogJSON)
	if err != nil {
		return Result{}, err
	}
	catBytes, err := cat.Bytes()
	if err != nil {
		return Result{}, errorf(CodeUsage, "the --tool-desc file gives a tool params that are not JSON")
	}
	turns, err := src.ListTurns(ctx, rows.Turn.ConversationID)
	if err != nil {
		return Result{}, err
	}
	i := slices.IndexFunc(turns, func(t store.TurnRecord) bool { return t.ID == rows.Turn.ID })
	if i < 0 {
		return Result{}, ostore.ErrNotFound
	}
	events, err := src.ListEvents(ctx, rows.Turn.ConversationID)
	if err != nil {
		return Result{}, err
	}
	// The turns a conversation context covers were not sent: its text stood for them (migration 0061).
	convContext, through, err := src.TurnContext(ctx, rows.Turn.ConversationID, rows.Turn.ID)
	if err != nil {
		return Result{}, err
	}
	sent := slices.DeleteFunc(slices.Clone(turns[:i]), func(t store.TurnRecord) bool { return t.TurnSeq <= through })
	prior, err := turn.PriorsAfter(sent, events, func(id string) ([]store.TurnStep, error) { return src.ListTurnSteps(ctx, id) }, through)
	if err != nil {
		return Result{}, err
	}
	in, err := turnInputs(ctx, src, rows, turns[:i], events)
	if err != nil {
		return Result{}, err
	}
	in.conversationContext = convContext

	dir := o.ScratchDir
	if dir == "" {
		tmp, err := os.MkdirTemp("", "inspect-fork-")
		if err != nil {
			return Result{}, errorf(CodeFailed, "the scratch directory could not be made")
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		dir = filepath.Join(tmp, "data")
	} else if !newOrEmpty(dir) {
		return Result{}, errorf(CodeUsage, "--scratch names a directory that is not new or empty")
	}
	st, err := store.Open(ctx, dir)
	if err != nil {
		return Result{}, errorf(CodeFailed, "the scratch database does not open")
	}
	f.scratch = st
	f.forkID, f.convID = forkIDs(rows.Turn.ID, o.FromStep)
	fin, err := f.run(ctx, rows, dest, prof, modelID, system, cat, catBytes, prior, in)
	dbPath := st.DBPath()
	if cerr := st.Close(); err == nil && cerr != nil {
		err = errorf(CodeFailed, "the scratch database did not close")
	}
	switch {
	case ctx.Err() != nil:
		return Result{}, errorf(CodeInterrupted, "the fork was interrupted")
	case err != nil:
		return Result{}, err
	case f.diverged != nil:
		return Result{}, errorf(CodeDiverged, "fork_prefix_diverged: step %d differs from the record (%s), so the fork stopped", f.diverged.step, f.diverged.field)
	case !f.reachedK:
		return Result{}, errorf(CodeDiverged, "fork_prefix_diverged: the fork ended before it reached step %d", o.FromStep)
	case fin.FinalWriteFailed || fin.WriteFailures > 0:
		return Result{}, errorf(CodeFailed, "the scratch database did not record every step of the fork")
	}
	res, err := f.result(ctx, dbPath, rows, source, class)
	if err != nil {
		return Result{}, err
	}
	if o.ScratchDir != "" {
		res.ScratchDB = dbPath
	}
	return res, nil
}

// endpointClass validates the endpoint with the egress rules and classes it. A loopback
// address that relays to a hosted provider is remote.
func endpointClass(endpoint string) (egress.ParsedDestination, string, error) {
	dest, err := egress.ValidateModelBaseURL(endpoint)
	if err != nil {
		return egress.ParsedDestination{}, "", errorf(CodeUsage, "--endpoint is not a model endpoint: plain HTTP goes only to a literal 127.0.0.1 or [::1], and any other host needs HTTPS")
	}
	if dest.Class == egress.ClassLoopbackHTTP && !openai.RelaysToHostedProvider(dest.CanonicalURL) {
		return dest, EndpointLoopback, nil
	}
	return dest, EndpointRemote, nil
}

var profiles = map[string]func() model.Profile{
	model.ProfileHostedNative: model.HostedNative,
	model.ProfileLocalNative:  model.LocalNative,
	model.ProfileJSONFallback: model.JSONFallback,
}

// pickProfile is the built-in profile named by the flag, else by the recorded name, else
// the one the app picks for the wire and the endpoint class; it carries wire.
func pickProfile(flag, recorded, wire, class string) (model.Profile, error) {
	if wire != string(model.WireNative) && wire != string(model.WireJSONFallback) {
		return model.Profile{}, errorf(CodeUsage, "--wire is native or json_fallback")
	}
	var p model.Profile
	switch mk, ok := profiles[flag]; {
	case flag != "" && !ok:
		return model.Profile{}, errorf(CodeUsage, "--profile is hosted_native, local_native or json_fallback")
	case ok:
		p = mk()
	case profiles[recorded] != nil:
		p = profiles[recorded]()
	case wire == string(model.WireJSONFallback):
		p = model.JSONFallback()
	case class == EndpointLoopback:
		p = model.LocalNative()
	default:
		p = model.HostedNative()
	}
	p.Wire = model.Wire(wire)
	return p, nil
}

func newOrEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	return errors.Is(err, fs.ErrNotExist) || err == nil && len(entries) == 0
}

// outcomeAwaiting is the outcome that the engine records for the tool step of an interactive
// call that ran and opened its question (internal/turn, engine.go).
const outcomeAwaiting = "awaiting_user"

// inputs are what the app gave the source turn beside its stored rows: what started it, the
// events its user message carried, whether it diagnoses a reverted payment, and what it
// carried from the turn that asked its question.
type inputs struct {
	kind     turn.TurnKind
	events   []string
	diagnose bool
	carry    turn.Carry
	// compaction and window are the replay view and context window the source turn started
	// with, so a fork of a compacted turn sends the same history (migration 0056).
	compaction turn.CompactionState
	window     int
	// convPrivate and convUntrusted are the sticky conversation flags at turn start.
	convPrivate   bool
	convUntrusted bool
	// conversationContext is the conversation context text the source turn started with, or empty.
	conversationContext string
}

// parseEnvironmentFlags extracts sticky conversation flags from a turn's stored [Environment]
// block (the "flags: ..." line).
func parseEnvironmentFlags(env string) (convPrivate, convUntrusted bool) {
	for _, line := range strings.Split(env, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "flags:")
		if !ok {
			continue
		}
		for _, tok := range strings.Split(rest, ",") {
			switch strings.TrimSpace(tok) {
			case "private":
				convPrivate = true
			case "untrusted":
				convUntrusted = true
			}
		}
		break
	}
	return convPrivate, convUntrusted
}

// turnInputs rebuilds the inputs of the source turn from its diagnostics row, the events of
// its conversation, and the turns before it. An answer turn carries the flags of the turn
// that asked, which the ask_user tool read before it ran: the flags before the asking call, in
// that call's policy trace.
func turnInputs(ctx context.Context, src *ostore.Reader, rows turntrace.Rows, before []store.TurnRecord, events []store.Event) (inputs, error) {
	kind, ok := turn.KindOf(rows.Diag.TriggerKind)
	if !ok {
		return inputs{}, errorf(CodeNotForkable, "turn %s has a trigger kind that this build does not know", rows.Turn.ID)
	}
	prevSeq := 0
	if len(before) > 0 {
		prevSeq = before[len(before)-1].TurnSeq
	}
	in := inputs{kind: kind, events: turn.CarriedEvents(events, prevSeq, rows.Turn.TurnSeq)}
	raw, window, err := src.TurnCompactionStart(ctx, rows.Turn.ID)
	if err != nil {
		return inputs{}, err
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &in.compaction); err != nil {
			return inputs{}, errorf(CodeNotForkable, "turn %s has a compaction this build does not read", rows.Turn.ID)
		}
	}
	in.window = window
	in.convPrivate, in.convUntrusted = parseEnvironmentFlags(rows.Turn.Environment)
	for _, b := range before {
		if b.Tainted {
			in.convUntrusted = true
		}
	}
	for _, st := range rows.Steps {
		if st.Kind != store.StepTool {
			continue
		}
		var tr turn.PolicyTrace
		if json.Unmarshal([]byte(rows.StepDiag[st.N].PolicyTraceJSON), &tr) != nil {
			break
		}
		if tr.Policy != nil {
			in.convPrivate = in.convPrivate || tr.Policy.FlagsBefore.ConvPrivate
			in.convUntrusted = in.convUntrusted || tr.Policy.FlagsBefore.ConvUntrusted
			break
		}
		if tr.Ran {
			break
		}
	}
	in.diagnose = slices.ContainsFunc(events, func(e store.Event) bool {
		return e.FollowUpTurnID == rows.Turn.ID && e.Kind == store.EventReverted
	})
	if kind != turn.TurnAnswer {
		return in, nil
	}
	unknown := errorf(CodeNotForkable, "turn %s answers a question, and the call that asked it has no policy trace, so the flags it carries are unknown", rows.Turn.ID)
	var asking string
	for j := len(before) - 1; j >= 0; j-- {
		if before[j].State == store.TurnAwaitingUser {
			asking = before[j].ID
			break
		}
	}
	if asking == "" {
		return inputs{}, unknown
	}
	steps, err := src.ListTurnSteps(ctx, asking)
	if err != nil {
		return inputs{}, err
	}
	diag, err := src.ListStepDiagnostics(ctx, asking)
	if err != nil {
		return inputs{}, err
	}
	for _, st := range steps {
		if st.Kind != store.StepTool || st.Outcome != outcomeAwaiting {
			continue
		}
		var tr turn.PolicyTrace
		if json.Unmarshal([]byte(diag[st.N].PolicyTraceJSON), &tr) != nil || tr.Policy == nil {
			return inputs{}, unknown
		}
		in.carry = turn.Carry{PrivateRead: tr.Policy.FlagsBefore.PrivateRead, WebCall: tr.Policy.FlagsBefore.WebCall}
		return in, nil
	}
	return inputs{}, unknown
}

// forkIDs are the IDs of the forked turn and its scratch conversation, fixed by the source
// turn and the fork step.
func forkIDs(turnID string, from int) (string, string) {
	sum := sha256.Sum256([]byte("fork\x00" + turnID + "\x00" + strconv.Itoa(from)))
	return "turn_" + hex.EncodeToString(sum[:16]), "conv_" + hex.EncodeToString(sum[16:])
}

func isModelStep(k store.StepKind) bool { return k == store.StepModel || k == store.StepRepair }

// forker is the state of one fork. The engine calls it from one goroutine.
type forker struct {
	o           Options
	from        int
	srcByN      map[int]store.TurnStep
	srcDiag     map[int]store.StepDiagnostics
	modelNs     []int
	kIndex      int
	checkDigest bool
	specs       map[string]turn.Spec
	results     map[string]*answers
	fields      map[string]*fieldAnswers

	scratch        *store.Store
	forkID, convID string
	cancel         context.CancelFunc
	ask            turn.StepFunc

	asked    int
	appended int
	reachedK bool
	diverged *divergence
	miss     *miss
}

type divergence struct {
	step  int
	field string
}

type miss struct {
	step   int
	reason string
}

// answers are the stored results of one call key, served in stored order; the last repeats.
type answers struct {
	list []stored
	next int
}

// fieldAnswers are the recorded PolicyTrace fields of one call key, served in stored order.
type fieldAnswers struct {
	list [][]turn.Field
	next int
}

// stored is one stored result and the flags that the call set, from its trace.
type stored struct {
	res                                               turn.Result
	pageText, publicRead, draftsOff, saved, discarded bool
	draftID                                           string
}

// indexSource reads the Spec of each tool from the snapshot's specs_json (migration 28)
// and supplements it with the PolicyTrace of any tool the source called (for pre-28
// snapshots). It also indexes the results of each call that ran a tool. A call that a
// guard, the schema or the policy stopped has no stored result: the engine stops it again.
// An interactive call that ran and opened its question returned ok with no data; its stored
// result came later, from the answer, a decline or a later turn, so the stub never serves it.
func (f *forker) indexSource(source turntrace.TurnTrace, steps []store.TurnStep, specsJSON string) {
	f.specs = map[string]turn.Spec{}
	if specsJSON != "" {
		var raw map[string]*turn.SpecTrace
		if json.Unmarshal([]byte(specsJSON), &raw) == nil {
			for name, st := range raw {
				if spec, ok := replay.SpecOf(st); ok {
					f.specs[name] = spec
				}
			}
		}
	}
	traces := map[int]*turn.PolicyTrace{}
	for _, s := range source.Steps {
		if s.ToolStep != nil && s.ToolStep.Policy != nil {
			traces[s.N] = s.ToolStep.Policy
		}
	}
	for _, st := range steps {
		tr := traces[st.N]
		if st.Kind != store.StepTool || tr == nil {
			continue
		}
		if spec, ok := replay.SpecOf(tr.Spec); ok && tr.Known {
			if _, seen := f.specs[st.Tool]; !seen {
				f.specs[st.Tool] = spec
			}
		}
		key := callKey(st.Tool, []byte(st.ArgsJSON))
		if tr.Policy != nil && len(tr.Policy.Fields) > 0 {
			fs := make([]turn.Field, 0, len(tr.Policy.Fields))
			for _, fld := range tr.Policy.Fields {
				fs = append(fs, turn.Field{
					Name:           fld.Name,
					Role:           turn.FieldRole(fld.Role),
					Kind:           turn.ValueKind(fld.Kind),
					Origin:         turn.Origin(fld.Origin),
					Authority:      turn.AuthorityClass(fld.Authority),
					InRequest:      fld.InRequest,
					RequestHasKind: fld.RequestHasKind,
				})
			}
			if f.fields[key] == nil {
				f.fields[key] = &fieldAnswers{}
			}
			f.fields[key].list = append(f.fields[key].list, fs)
		}
		var res turn.Result
		switch {
		case !tr.Ran:
			continue
		case st.Outcome == outcomeAwaiting:
			res = turn.OK(nil)
		case st.ResultJSON == "" || json.Unmarshal([]byte(st.ResultJSON), &res) != nil:
			continue
		}
		var before turn.FlagsTrace
		if tr.Policy != nil {
			before = tr.Policy.FlagsBefore
		}
		after := tr.FlagsAfter
		saved := after.ActiveDrafts > before.ActiveDrafts || (after.ActiveDrafts == 0 && after.Drafted && !before.Drafted)
		discarded := after.ActiveDrafts < before.ActiveDrafts || (before.ActiveDrafts == 0 && before.Drafted && !after.Drafted)
		var draftID string
		if saved || discarded {
			var payload struct {
				Draft     string `json:"draft"`
				Discarded string `json:"discarded"`
			}
			if json.Unmarshal(res.Data, &payload) == nil {
				if saved {
					draftID = payload.Draft
				} else {
					draftID = payload.Discarded
				}
			}
		}
		if f.results[key] == nil {
			f.results[key] = &answers{}
		}
		isPrivateSpec := (tr.Spec != nil && tr.Spec.Reads == "private") || (tr.Spec == nil && f.specs[st.Tool].Reads == turn.ReadsPrivate)
		publicRead := tr.PublicRead || (tr.Policy != nil && isPrivateSpec && !before.PrivateRead && !after.PrivateRead)
		f.results[key].list = append(f.results[key].list, stored{res: res,
			pageText:   after.PageText && !before.PageText,
			publicRead: publicRead,
			draftsOff:  after.DraftsOff && !before.DraftsOff,
			saved:      saved, discarded: discarded, draftID: draftID})
	}
}

// catalogEntry is one tool of a snapshot's catalog_json, the bytes of Catalog.Bytes.
type catalogEntry struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Params      json.RawMessage `json:"params"`
}

// catalog is one stub for each snapshot tool, with the overrides of --tool-desc.
func (f *forker) catalog(catalogJSON string) (turn.Catalog, error) {
	var entries []catalogEntry
	if err := json.Unmarshal([]byte(catalogJSON), &entries); err != nil {
		return nil, errorf(CodeNotForkable, "the catalog of the config snapshot does not read")
	}
	for name, ov := range f.o.Tools {
		i := slices.IndexFunc(entries, func(e catalogEntry) bool { return e.Name == name })
		if i < 0 {
			return nil, errorf(CodeUsage, "the --tool-desc file names a tool that the snapshot catalog does not hold")
		}
		if ov.Description != nil {
			entries[i].Description = *ov.Description
		}
		if ov.Params != nil {
			entries[i].Params = ov.Params
		}
	}
	cat := make(turn.Catalog, 0, len(entries))
	for _, e := range entries {
		spec, known := f.specs[e.Name]
		cat = append(cat, &stub{f: f, name: e.Name, description: e.Description, params: e.Params, spec: spec, known: known})
	}
	if err := cat.Check(); err != nil {
		return nil, errorf(CodeNotForkable, "the catalog of the config snapshot repeats a tool name")
	}
	return cat, nil
}

// stub answers calls to one snapshot tool from the stored results. A tool that the source
// never called has no known Spec; it declares the empty Spec, the one that no guard or
// policy rule reads, so its call reaches Exec and ends the fork there.
type stub struct {
	f                 *forker
	name, description string
	params            json.RawMessage
	spec              turn.Spec
	known             bool
}

func (s *stub) Name() string            { return s.name }
func (s *stub) Description() string     { return s.description }
func (s *stub) Params() json.RawMessage { return s.params }
func (s *stub) Spec() turn.Spec         { return s.spec }
func (s *stub) ExtractFields(_ context.Context, args json.RawMessage) ([]turn.Field, error) {
	if fa := s.f.fields[callKey(s.name, args)]; fa != nil && len(fa.list) > 0 {
		out := fa.list[min(fa.next, len(fa.list)-1)]
		fa.next++
		return out, nil
	}
	return nil, nil
}
func (s *stub) Exec(ctx context.Context, call model.Call) (turn.Result, error) {
	return s.f.answer(ctx, s, call), nil
}

func (f *forker) answer(ctx context.Context, s *stub, call model.Call) turn.Result {
	key := callKey(call.Name, call.Args)
	if !s.known {
		return f.stop(report.MissNoSpec)
	}
	if a := f.results[key]; a != nil {
		r := a.list[min(a.next, len(a.list)-1)]
		a.next++
		if r.pageText {
			turn.MarkWebEvidence(ctx)
		}
		if r.publicRead {
			turn.MarkPublicRead(ctx)
		}
		res := r.res
		res.DisableDrafts, res.DraftSaved, res.DraftDiscarded, res.DraftID = r.draftsOff, r.saved, r.discarded, r.draftID
		return res
	}
	if res, ok := f.o.Mocks[key]; ok {
		return res
	}
	return f.stop(report.MissNoResult)
}

// stop ends the fork at the running call with no result: the engine records the step as
// stopped and ends the turn.
func (f *forker) stop(reason string) turn.Result {
	f.miss = &miss{step: f.appended, reason: reason}
	f.cancel()
	return turn.Result{}
}

func (f *forker) diverge(step int, field string) {
	if f.diverged == nil {
		f.diverged = &divergence{step: step, field: field}
	}
	f.cancel()
}

// step is the engine's step function: the stored output before the fork step, then the
// model. At the fork step it checks the request against the record first.
func (f *forker) step(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
	j := f.asked
	f.asked++
	switch {
	case j < f.kIndex:
		return f.scripted(f.modelNs[j]), nil
	case j == f.kIndex:
		f.reachedK = true
		d := f.srcDiag[f.from]
		switch {
		case f.appended != f.from:
			f.diverge(f.from, "missing")
		case hasNotice(req) != (d.BudgetNotice != nil && *d.BudgetNotice):
			f.diverge(f.from, "budget_notice")
		case f.checkDigest && !sameDigest(req, d.RequestDigest):
			f.diverge(f.from, "request")
		}
		if f.diverged != nil {
			return model.Outcome{Stopped: true}, nil
		}
	}
	return f.ask(ctx, req, onText)
}

// scripted is the stored output of model step n, at no token cost.
func (f *forker) scripted(n int) model.Outcome {
	st := f.srcByN[n]
	out := model.Outcome{Text: st.Text, Finish: f.srcDiag[n].FinishReason}
	for _, c := range st.Calls {
		out.Calls = append(out.Calls, model.Call{Name: c.Name, Args: bytes.Clone(c.Args)})
	}
	return out
}

func hasNotice(req model.Request) bool {
	h := req.History
	return len(h) > 0 && h[len(h)-1].Role == model.RoleUser && h[len(h)-1].Text == turn.BudgetNotice()
}

func sameDigest(req model.Request, digest string) bool {
	shape, err := turn.ShapeRequest(req)
	return err == nil && digest != "" && shape.Digest == digest
}

// check compares a step before the fork step, after the engine wrote it, with the stored
// row, and a model step's budget notice and request digest with the stored ones.
func (f *forker) check(ctx context.Context, st store.TurnStep) {
	if st.N >= f.from || f.diverged != nil {
		return
	}
	want, ok := f.srcByN[st.N]
	if !ok {
		f.diverge(st.N, "missing")
		return
	}
	got, err := f.readBack(ctx, st.N)
	if err != nil {
		f.diverge(st.N, "unreadable")
		return
	}
	if field := differ(want, got); field != "" {
		f.diverge(st.N, field)
		return
	}
	if !isModelStep(st.Kind) {
		return
	}
	d := f.srcDiag[st.N]
	notice := st.Diag != nil && st.Diag.BudgetNotice != nil && *st.Diag.BudgetNotice
	switch {
	case notice != (d.BudgetNotice != nil && *d.BudgetNotice):
		f.diverge(st.N, "budget_notice")
	case f.checkDigest && (st.Diag == nil || d.RequestDigest == "" || st.Diag.RequestDigest != d.RequestDigest):
		f.diverge(st.N, "request")
	}
}

func (f *forker) readBack(ctx context.Context, n int) (store.TurnStep, error) {
	steps, err := f.scratch.ListTurnSteps(ctx, f.forkID)
	if err != nil {
		return store.TurnStep{}, err
	}
	if i := slices.IndexFunc(steps, func(s store.TurnStep) bool { return s.N == n }); i >= 0 {
		return steps[i], nil
	}
	return store.TurnStep{}, store.ErrNotFound
}

// differ names the first field of a step row that differs between the source row a and the
// forked row b, or "". A source step of an interactive call that opened its question had no
// result when the engine wrote it, whatever result its question wrote later.
func differ(a, b store.TurnStep) string {
	if a.Kind == store.StepTool && a.Outcome == outcomeAwaiting {
		a.ResultJSON = ""
	}
	switch {
	case a.Kind != b.Kind:
		return "kind"
	case a.Tool != b.Tool:
		return "tool"
	case a.CallID != b.CallID:
		return "call_id"
	case a.ArgsJSON != b.ArgsJSON:
		return "args"
	case !slices.EqualFunc(a.Calls, b.Calls, func(x, y store.StepCall) bool { return x.ID == y.ID && x.Name == y.Name && bytes.Equal(x.Args, y.Args) }):
		return "calls"
	case a.ResultJSON != b.ResultJSON:
		return "result"
	case a.Text != b.Text:
		return "text"
	case a.Outcome != b.Outcome:
		return "outcome"
	case a.Code != b.Code:
		return "code"
	}
	return ""
}

// recorder is the engine's store: the scratch database, with a check of each step before
// the fork step once it is written.
type recorder struct {
	*store.Store
	f *forker
}

func (r recorder) AppendStep(ctx context.Context, turnID string, st store.TurnStep) error {
	if err := r.Store.AppendStep(ctx, turnID, st); err != nil {
		return err
	}
	r.f.appended = st.N
	return nil
}

func (r recorder) FinishStep(ctx context.Context, turnID string, st store.TurnStep) error {
	if err := r.Store.FinishStep(ctx, turnID, st); err != nil {
		return err
	}
	r.f.check(ctx, st)
	return nil
}

// journal files the fork's model requests in the scratch database.
type journal struct{ st *store.Store }

func (j journal) BeginEgressAttempt(ctx context.Context, rec egress.AttemptRecord) error {
	return j.st.RecordEgressStart(ctx, store.EgressAttempt{
		AttemptID: rec.AttemptID, Purpose: store.EgressPurpose(rec.Purpose), DestinationLabel: rec.DestinationLabel, CorrelationID: rec.CorrelationID,
		StartedAtMs: rec.StartedAtMs, Scope: rec.Scope, Party: store.EgressParty(rec.Party), RequestBytes: rec.RequestBytes, Summary: rec.Summary,
	})
}

func (j journal) FinishEgressAttempt(ctx context.Context, attemptID string, outcome egress.Outcome, completedAtMs int64) error {
	return j.st.FinishEgressAttempt(ctx, attemptID, store.EgressOutcome(outcome), completedAtMs)
}

// run writes the scratch conversation and turn and drives the engine over them.
func (f *forker) run(ctx context.Context, rows turntrace.Rows, dest egress.ParsedDestination, prof model.Profile, modelID, system string,
	cat turn.Catalog, catBytes []byte, prior []turn.Prior, in inputs) (turn.Final, error) {
	st, d := f.scratch, rows.Diag
	failed := errorf(CodeFailed, "the scratch database could not record the fork")
	now := time.Now().UnixMilli()
	if err := st.CreateConversation(ctx, store.Conversation{ID: f.convID, Name: "fork", DestinationFingerprint: scratchFingerprint,
		ExplainOnly: d.ExplainOnly, CreatedAtMs: now, UpdatedAtMs: now}); err != nil {
		return turn.Final{}, failed
	}
	// Filler rows give the user message the recorded turn_seq, which Project writes into
	// the ID of each call.
	for seq := 1; seq < rows.Turn.TurnSeq; seq++ {
		if _, err := st.AppendMessage(ctx, store.Message{ConversationID: f.convID, Role: store.RoleSystem, Status: store.StatusComplete, CreatedAtMs: now, UpdatedAtMs: now}); err != nil {
			return turn.Final{}, failed
		}
	}
	user, assistant, err := st.StartTurn(ctx, store.TurnStart{
		ConversationID: f.convID,
		User:           store.Message{Role: store.RoleUser, TurnID: f.forkID, Text: rows.Turn.ScreenedUserText, Status: store.StatusComplete, CreatedAtMs: now, UpdatedAtMs: now},
		Assistant:      store.Message{Role: store.RoleAssistant, TurnID: f.forkID, Status: store.StatusStreaming, CreatedAtMs: now, UpdatedAtMs: now},
		Turn: &store.NewTurn{
			ConfigHash: turn.ConfigHashOf(system, catBytes, string(prof.Wire), scratchFingerprint), ScreenedUserText: rows.Turn.ScreenedUserText, Environment: rows.Turn.Environment,
			Diagnostics: &store.NewTurnDiagnostics{
				Turn: store.TurnDiagnostics{TriggerKind: d.TriggerKind, PrivacyMode: d.PrivacyMode, ProfileName: prof.Name, Stream: d.Stream, ExplainOnly: d.ExplainOnly,
					MaxModelSteps: d.MaxModelSteps, MaxToolCalls: d.MaxToolCalls, MaxCallsPerStep: d.MaxCallsPerStep},
				Snapshot: store.ConfigSnapshot{SystemPrompt: system, CatalogJSON: string(catBytes), SpecsJSON: rows.Snapshot.SpecsJSON, Wire: string(prof.Wire), DestinationFingerprint: scratchFingerprint, ModelID: modelID},
			},
		},
	})
	if err != nil || user.Seq != rows.Turn.TurnSeq {
		return turn.Final{}, failed
	}

	cfg := egress.ModelEndpointConfig{BaseURL: dest.CanonicalURL, DestinationLabel: "fork", BearerToken: f.o.Credential,
		AllowedRoutes: openai.ResolveRoutes("", dest.CanonicalURL).AllowedRoutes(), Journal: journal{st}}
	if openai.IsAnthropic("", dest.CanonicalURL) {
		cfg.AuthHeaderName = "x-api-key"
		cfg.ExtraHeaders = map[string]string{"anthropic-version": "2023-06-01"}
	}
	ep, err := egress.NewModelEndpoint(cfg)
	if err != nil {
		return turn.Final{}, errorf(CodeUsage, "the model endpoint does not open: check --endpoint and the credential")
	}
	defer ep.Close()
	sensitive := [][]byte{[]byte(dest.CanonicalURL)}
	if len(f.o.Credential) > 0 {
		sensitive = append(sensitive, f.o.Credential)
	}
	redactor := openai.NewRedactor(sensitive, nil)
	client := openai.NewClient()
	f.ask = func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
		return client.Step(ctx, ep, "", dest.CanonicalURL, prof, req, onText, redactor)
	}

	runCtx, cancel := context.WithCancel(core.WithScope(ctx, f.forkID))
	defer cancel()
	f.cancel = cancel
	// A fork gets the web budgets a user turn gets from its profile; a follow-up keeps its
	// recorded budgets, as the app runs it (followUpBudget in internal/app).
	webSteps, webCalls := prof.Budgets.WebMaxModelSteps, prof.Budgets.WebMaxToolCalls
	if in.kind == turn.TurnEvent {
		webSteps, webCalls = 0, 0
	}
	fin := turn.NewEngine(recorder{Store: st, f: f}, nil).Run(runCtx, turn.Turn{
		ID: f.forkID, ConversationID: f.convID, AssistantMessageID: assistant.ID, ModelID: modelID, Stream: d.Stream,
		CallTimeout: prof.Budgets.CallTimeout, TurnTimeout: prof.Budgets.TurnTimeout,
		MaxModelSteps: d.MaxModelSteps, MaxToolCalls: d.MaxToolCalls, MaxCallsPerStep: d.MaxCallsPerStep,
		WebMaxModelSteps: webSteps, WebMaxToolCalls: webCalls,
		Catalog: cat, Prior: prior, Kind: in.kind, Diagnose: in.diagnose, Carry: in.carry, Events: in.events,
		ConvPrivate: in.convPrivate, ConvUntrusted: in.convUntrusted,
		UserText: rows.Turn.ScreenedUserText, TurnSeq: rows.Turn.TurnSeq, Environment: rows.Turn.Environment,
		ExplainOnly: d.ExplainOnly, SystemPrompt: system,
		Compaction: in.compaction, ContextWindow: in.window, ConversationContext: in.conversationContext,
		Step:        f.step,
		ScreenReply: screenReply,
		Classify:    classify,
	})
	return fin, nil
}

// screenReply is the deterministic secret screen of the app's model-output screen. It
// cannot test handles against the vault, which the reader never opens.
func screenReply(_ context.Context, text string) (string, error) {
	out, found := secret.RedactReply(text, nil)
	if len(found) == 0 {
		return text, nil
	}
	return out, nil
}

// classify maps a model step error to a fork-local code from a closed list.
func classify(err error) (string, string) {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, egress.ErrTimeout):
		return "timeout", "The model request timed out."
	case errors.Is(err, openai.ErrAuthFailed):
		return "auth_failed", "The model provider rejected the credential."
	case errors.Is(err, openai.ErrEndpointNotFound):
		return "endpoint_not_found", "The model endpoint or model ID was not found."
	case errors.Is(err, openai.ErrRateLimited):
		return "rate_limited", "The model provider limited the rate of requests."
	case errors.Is(err, openai.ErrMidStreamError), errors.Is(err, openai.ErrIncompleteStream):
		return "stream_failed", "The model stream ended with an error."
	case errors.Is(err, openai.ErrOutputTooLarge):
		return "output_too_large", "The model answer was too large."
	case errors.Is(err, openai.ErrProviderError):
		return "provider_error", "The model provider returned an error."
	case errors.Is(err, egress.ErrTLSFailed):
		return "tls_failed", "The TLS handshake with the model endpoint failed."
	case errors.Is(err, egress.ErrNonPublic), errors.Is(err, egress.ErrRedirectRefused), errors.Is(err, egress.ErrInvalidURL):
		return "destination_refused", "The egress rules refused the model endpoint."
	}
	return "network_error", "The model request failed."
}

// result reads the forked turn from the scratch database and compares it with the source.
func (f *forker) result(ctx context.Context, dbPath string, rows turntrace.Rows, source turntrace.TurnTrace, class string) (Result, error) {
	r, err := ostore.Open(ctx, dbPath)
	if err != nil {
		return Result{}, errorf(CodeFailed, "the scratch database does not open read-only")
	}
	defer func() { _ = r.Close() }()
	forked, err := report.LoadTrace(ctx, r, f.forkID, turntrace.Structural)
	if err != nil {
		return Result{}, err
	}
	steps, err := r.ListTurnSteps(ctx, f.forkID)
	if err != nil {
		return Result{}, err
	}
	overrides := f.o.Overrides
	if overrides == nil {
		overrides = []string{}
	}
	rep := report.Fork{SchemaVersion: report.SchemaVersion, Kind: report.KindFork, Content: turntrace.ContentStructural, SourceTurnID: rows.Turn.ID,
		FromStep: f.from, Overrides: overrides, Endpoint: class, Ended: report.ForkEnd{Outcome: report.ForkFinished},
		FirstDifference: firstDifference(rows.Steps, steps, f.from), Comparison: report.ForkComparison(source, forked, f.o.FailuresOnly)}
	if m := f.miss; m != nil {
		n := m.step
		rep.Ended = report.ForkEnd{Outcome: report.ForkStubMiss, Reason: m.reason, Step: &n}
		if i := slices.IndexFunc(forked.Steps, func(s turntrace.Step) bool { return s.N == n }); i >= 0 && forked.Steps[i].ToolStep != nil {
			ts := forked.Steps[i].ToolStep
			shape := ts.ArgsShape
			rep.Ended.Tool, rep.Ended.ArgsShape = ts.Tool, &shape
		}
	}
	if f.o.WithContent {
		ct, err := report.LoadTrace(ctx, r, f.forkID, turntrace.StepContent)
		if err != nil {
			return Result{}, err
		}
		mv := *ct.ModelView
		kept := map[int]bool{}
		for _, p := range rep.Comparison.Steps {
			if p.B != nil {
				kept[p.B.N] = true
			}
		}
		mv.Steps = slices.DeleteFunc(slices.Clone(mv.Steps), func(s turntrace.StepView) bool { return s.N < f.from || f.o.FailuresOnly && !kept[s.N] })
		rep.Content, rep.ModelView = turntrace.ContentModelView, &mv
	}
	return Result{Report: rep, Trace: forked}, nil
}

// firstDifference is the first step from from on whose row differs between the source and
// the fork, or that only one of them has.
func firstDifference(src, forked []store.TurnStep, from int) *int {
	a, b := map[int]store.TurnStep{}, map[int]store.TurnStep{}
	last := 0
	for _, s := range src {
		a[s.N], last = s, max(last, s.N)
	}
	for _, s := range forked {
		b[s.N], last = s, max(last, s.N)
	}
	for n := from; n <= last; n++ {
		x, okA := a[n]
		y, okB := b[n]
		if okA != okB || okA && differ(x, y) != "" {
			return &n
		}
	}
	return nil
}
