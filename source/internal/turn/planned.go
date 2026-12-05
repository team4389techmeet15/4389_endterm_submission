package turn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"accesslayer/internal/capflow"
	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

// Planned turns (DA-84, Proposed). The model plans before it sees any data: it writes a
// short program from the user's own words and the tool list, and the capability-flow layer
// (internal/capflow) runs it. Tool results reach the model only through the quarantined
// reader, and every tool call passes a policy that sees where each argument came from.
//
// A planned turn is stored exactly like a turn of the tool loop: each tool call is a model
// step that names the call, then the tool step with its result, so a later turn replays it.
// The planner's and the reader's own model steps name no call, so replay leaves them out:
// the program and anything the reader read never enter a later prompt. A turn that read
// page text is tainted as before and replays only its final text.

// PlannedTool is how the app describes one catalog tool to a planned turn.
type PlannedTool struct {
	// Skip leaves the tool out of planned turns.
	Skip bool
	// Trusted says the result is data the user controls, such as saved contacts or the
	// user's own balance. A tool whose Spec ingests page text is never trusted.
	Trusted bool
	// ArgsOnlySelect says the arguments only choose what the tool returns and never appear
	// in the result (capflow.Tool.ArgsOnlySelect).
	ArgsOnlySelect bool
	// Policy decides each call. Nil derives one from the Spec: reads are allowed, drafts
	// need trusted inputs or a confirmation, local writes refuse untrusted inputs, and
	// permissions always ask.
	Policy capflow.Policy
}

// Planned configures RunPlanned.
type Planned struct {
	// Describe returns how a planned turn treats each catalog tool.
	Describe func(name string, spec Spec) PlannedTool
	// Confirmer asks the user about a call that a policy flagged. Nil refuses such calls.
	Confirmer capflow.Confirmer
	// MaxAttempts bounds the planner's programs: one plan and its repairs. Zero means 3.
	MaxAttempts int
	// HistoryTurns is how many earlier user messages the planner sees. Zero means 8.
	HistoryTurns int
	// Reader is the quarantined reader's model. Nil uses the turn's own model.
	Reader *PlannedModel
	// PromptStaysLocal refuses the turn unless the planner, which reads the user's
	// message, and the reader, which reads text the planner wrote, both run on this
	// computer and forward nowhere (PlannerLocal and PlannedModel.Local). The app sets
	// both facts; the engine cannot tell a loopback server that forwards to a provider.
	PromptStaysLocal bool
	// PlannerLocal says the turn's own model runs on this computer and forwards nowhere.
	PlannerLocal bool
	// ReaderMaxBytes bounds one reader request, so text is read in parts that fit a
	// small model's context window (capflow.Config.ReaderMaxBytes). Zero means one part.
	ReaderMaxBytes int
	// ReaderMaxFields bounds the fields of one reader class (capflow.Config.ReaderMaxFields).
	ReaderMaxFields int
	// Templates are reviewed programs for common requests. The reader model chooses one
	// and copies its slots from the message before the planner is asked; a message that
	// fits none goes to the planner (planned_templates.go).
	Templates []PlanTemplate
}

// PlannedModel is a model a planned turn calls apart from the turn's own model.
type PlannedModel struct {
	ModelID string
	Step    StepFunc
	// LocalModel is the canonical host and port of a loopback server, which serves one
	// request at a time (Turn.LocalModel). Empty for a hosted model.
	LocalModel string
	// CallTimeout bounds each call; zero means the turn's CallTimeout.
	CallTimeout time.Duration
	// Local says the model runs on this computer and forwards nowhere.
	Local bool
}

// CodePromptNotLocal ends a planned turn that would send the user's message, or text the
// planner wrote from it, to a model that is not on this computer.
const CodePromptNotLocal = "PROMPT_NOT_LOCAL"

// Reader principals of a planned turn. Private tool results may be read by the
// quarantined reader, which is the turn's own model and sees what the tool loop's model
// sees, and by the RPC, which already serves the user's own addresses. Neither the web nor
// third-party services (PrincipalService) may read private tool results.
const (
	PrincipalRPC     = "rpc"
	PrincipalService = "service"
	principalReader  = "qllm"
)

// CodePlanFailed ends a planned turn whose program failed after its repairs.
const CodePlanFailed = "PLAN_FAILED"

// errPlannedStop stops the planner after the engine already chose how the turn ends.
var errPlannedStop = errors.New("turn: planned turn stopped")

type plannedRun struct {
	r   *run
	p   Planned
	end *ending // set when the engine ended the turn: a failed write, a stop, a timeout
	// params holds each tool's top-level JSON types, to convert planner values to the
	// schema's types.
	params map[string]map[string]string
}

// RunPlanned runs t as a planned turn. t is prepared as for Run; its Catalog is the tool
// list the planner may call.
func (e *Engine) RunPlanned(ctx context.Context, t Turn, p Planned) Final {
	now := e.clock().UnixMilli()
	flags := Flags{
		Diagnose:      t.Diagnose,
		PrivateRead:   t.Carry.PrivateRead,
		WebCall:       t.Carry.WebCall,
		ConvPrivate:   t.ConvPrivate || t.Carry.PrivateRead,
		ConvUntrusted: t.ConvUntrusted,
	}
	r := &run{e: e, t: t, ctx: ctx, lastNoticeMs: now, lastPersistMs: now, flags: flags,
		repeats: make(map[string]*repeat), fails: make(map[string]int), schemas: compileCatalogSchemas(t.Catalog),
		window: t.ContextWindow, compact: compactionFrom(t.Compaction)}
	defer func() {
		if r.endBudget != nil {
			r.endBudget()
		}
	}()
	pr := &plannedRun{r: r, p: p, params: map[string]map[string]string{}}
	return r.finish(pr.drive())
}

func (pr *plannedRun) drive() ending {
	r := pr.r
	if err := r.ctx.Err(); err != nil {
		return r.endOnContext(err)
	}
	if r.t.Kind != TurnUser {
		return r.failed(CodePlanFailed, "Only a message you send can start a planned turn.", "")
	}
	if pr.p.PromptStaysLocal {
		if !pr.p.PlannerLocal {
			return r.failed(CodePromptNotLocal, "Planned turns keep your message on this computer, and this chat's model is not on this computer. Choose a local model for this chat.", "")
		}
		if pr.p.Reader != nil && !pr.p.Reader.Local {
			return r.failed(CodePromptNotLocal, "Planned turns keep your message on this computer, and the reading model is not on this computer. Choose a local reading model.", "")
		}
	}
	tools, err := pr.tools()
	if err != nil {
		return r.failed(CodeInternal, "The tools could not be prepared for planning.", "")
	}
	// The time budget covers the whole plan, so it starts before the first model call.
	r.startBudget()
	attempts := pr.p.MaxAttempts
	if attempts <= 0 {
		attempts = 3
	}
	agent := &capflow.Agent{
		Planner: capflow.ModelFunc(func(ctx context.Context, req model.Request) (model.Outcome, error) {
			return pr.modelStep(ctx, req, true)
		}),
		PlannerModelID: r.t.ModelID,
		QLLM: capflow.NewExtractor(capflow.ModelFunc(func(ctx context.Context, req model.Request) (model.Outcome, error) {
			return pr.modelStep(ctx, req, false)
		}), pr.readerModelID()),
		QLLMReader:      principalReader,
		Tools:           tools,
		Confirmer:       pr.p.Confirmer,
		MaxAttempts:     attempts,
		ReaderMaxBytes:  pr.p.ReaderMaxBytes,
		ReaderMaxFields: pr.p.ReaderMaxFields,
	}
	tmpl, vars, cErr := pr.chooseTemplate()
	if pr.end != nil {
		return *pr.end
	}
	if cErr != nil {
		return r.failed(CodeTemplateConfig, "The plan templates could not be used.", "")
	}
	var res capflow.Result
	var runErr error
	if tmpl != nil {
		res, runErr = pr.runTemplate(agent, tmpl, vars)
	} else {
		res, runErr = agent.Run(r.ctx, pr.request())
	}
	if pr.end != nil {
		return *pr.end
	}
	if err := r.ctx.Err(); err != nil {
		return r.endOnContext(err)
	}
	text := strings.TrimSpace(res.Text())
	if runErr != nil {
		switch {
		case errors.Is(runErr, errPlannedStop):
			return r.failed(CodeInternal, "The turn ended.", text)
		case errors.Is(runErr, model.ErrMalformedOutput):
			return r.failed(CodeModelInvalid, "The model's answer did not match the expected format.", text)
		case errors.Is(runErr, capflow.ErrNoProgram):
			return r.failed(CodeModelInvalid, "The model did not write a plan.", text)
		}
		code, msg := r.t.Classify(runErr)
		return r.failed(code, msg, text)
	}
	if res.Err != nil {
		switch res.Err.Type {
		case "PolicyDeniedError":
			// A refusal, or the user declining a confirmation, ends the turn. The user may
			// read every value, so the message is shown as written.
			return ending{state: store.TurnRefused, status: store.StatusComplete,
				text: joinPlanText(text, "I stopped here: "+res.Err.Msg+".")}
		case "LimitError":
			return r.failed(CodeBudget, "The plan reached its work limit.", text)
		}
		return r.failed(CodePlanFailed, "The plan could not be completed.", text)
	}
	if text == "" {
		if r.flags.Drafted {
			return ending{state: store.TurnAnswered, status: store.StatusComplete}
		}
		return r.failed(CodeModelInvalid, "The plan finished without an answer.", "")
	}
	return ending{state: store.TurnAnswered, status: store.StatusComplete, text: text}
}

func joinPlanText(a, b string) string {
	if a == "" {
		return b
	}
	return a + "\n\n" + b
}

// request is what the planner reads: the user's earlier messages in this chat, the app's
// event notices, the current message and the [Environment] block. Every part is the
// user's own words or text Go wrote; no tool result and no model answer is included.
func (pr *plannedRun) request() string {
	t := pr.r.t
	n := pr.p.HistoryTurns
	if n <= 0 {
		n = 8
	}
	var earlier []string
	for _, p := range t.Prior {
		if strings.TrimSpace(p.UserText) != "" {
			earlier = append(earlier, p.UserText)
		}
	}
	if len(earlier) > n {
		earlier = earlier[len(earlier)-n:]
	}
	var b strings.Builder
	if len(earlier) > 0 {
		b.WriteString("My earlier messages in this chat, oldest first:\n")
		for _, e := range earlier {
			b.WriteString("- " + strings.ReplaceAll(e, "\n", " ") + "\n")
		}
		b.WriteString("\n")
	}
	for _, ev := range t.Events {
		b.WriteString(ev + "\n")
	}
	b.WriteString(t.UserText)
	if t.Environment != "" {
		b.WriteString("\n\n" + t.Environment)
	}
	return b.String()
}

// modelStep sends one planner or reader request through the turn's model, under the same
// local-model lock, call timeout and step budget as the tool loop, and records it as a
// model step that names no call.
func (pr *plannedRun) modelStep(ctx context.Context, req model.Request, planner bool) (model.Outcome, error) {
	r := pr.r
	if pr.end != nil {
		return model.Outcome{}, errPlannedStop
	}
	if r.modelSteps >= r.maxModelSteps() || r.timeUp() {
		end := r.failed(CodeBudget, "The turn reached its limit before the plan finished.", "")
		pr.end = &end
		return model.Outcome{}, errPlannedStop
	}
	r.modelSteps++
	// The planner uses the turn's model; the reader uses its own when one is set.
	stepFn, lockKey, timeout := r.t.Step, r.t.LocalModel, r.t.CallTimeout
	if !planner && pr.p.Reader != nil {
		stepFn, lockKey = pr.p.Reader.Step, pr.p.Reader.LocalModel
		if pr.p.Reader.CallTimeout > 0 {
			timeout = pr.p.Reader.CallTimeout
		}
	}
	release, err := r.e.acquire(ctx, lockKey, func() { r.notifyStep(NoticeWaiting, "Waiting for the local model") })
	if err != nil {
		end := r.endOnContext(err)
		pr.end = &end
		return model.Outcome{}, errPlannedStop
	}
	defer release()
	if planner {
		r.notifyStep(NoticeModel, "Planning")
	} else {
		r.notifyStep(NoticeModel, "Reading")
	}
	step := store.TurnStep{N: len(r.steps) + 1, Kind: store.StepModel, StartedMs: r.nowMs()}
	if err := r.write(func(ctx context.Context) error { return r.e.store.AppendStep(ctx, r.t.ID, step) }); err != nil {
		end := r.failed(CodeHistoryWrite, "The turn could not be recorded, so the model was not asked.", "")
		pr.end = &end
		return model.Outcome{}, errPlannedStop
	}
	callCtx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	req.Stream = false
	if planner || pr.p.Reader == nil {
		req.CacheKey = r.t.CacheKey
	} else {
		// The reader is another model: it gets the model ID of its own server and no
		// prompt-cache key of the conversation.
		req.ModelID = pr.p.Reader.ModelID
	}
	out, stepErr := stepFn(callCtx, req, func(string) {})
	if errors.Is(callCtx.Err(), context.DeadlineExceeded) && stepErr == nil {
		stepErr = context.DeadlineExceeded
	}
	cancel()
	step.EndedMs = r.nowMs()
	step.PromptTokens, step.OutputTokens = out.Usage.PromptTokens, out.Usage.OutputTokens
	step.Diag = r.modelDiagnostics(req, false, out)
	switch {
	case out.Stopped || r.canceled():
		step.Outcome = outcomeStopped
	case stepErr != nil:
		step.Outcome = outcomeError
		step.Code, _ = r.t.Classify(stepErr)
	default:
		step.Outcome = outcomeReply
		if planner {
			// The program is built from the user's words only. It is kept for the Record
			// view; a step that names no call never replays.
			step.Text = capflow.ExtractCode(out.Text)
		}
	}
	if end := r.finishStep(step); end != nil {
		pr.end = end
		return model.Outcome{}, errPlannedStop
	}
	if out.Stopped || r.canceled() {
		end := r.stopped("")
		pr.end = &end
		return model.Outcome{}, errPlannedStop
	}
	return out, stepErr
}

func (pr *plannedRun) readerModelID() string {
	if pr.p.Reader != nil {
		return pr.p.Reader.ModelID
	}
	return pr.r.t.ModelID
}

// tools wraps the catalog for the planner. Interactive tools are left out: a planned turn
// asks the user through policy confirmations instead.
func (pr *plannedRun) tools() ([]*capflow.Tool, error) {
	var out []*capflow.Tool
	for _, t := range pr.r.t.Catalog {
		spec := t.Spec()
		var d PlannedTool
		if pr.p.Describe != nil {
			d = pr.p.Describe(t.Name(), spec)
		}
		if d.Skip || spec.Interactive {
			continue
		}
		params, types, err := plannedParams(t.Params())
		if err != nil {
			return nil, fmt.Errorf("turn: tool %s: %w", t.Name(), err)
		}
		pr.params[t.Name()] = types
		ct := &capflow.Tool{
			Name:           t.Name(),
			Description:    t.Description(),
			Params:         params,
			Returns:        capflow.TypeAny,
			ReturnDesc:     "the tool's result as a dict. Pass it to query_ai_assistant to pick out a value whose field you do not know.",
			TrustedOutput:  d.Trusted && !spec.Ingests,
			ArgsOnlySelect: d.ArgsOnlySelect,
			Policy:         d.Policy,
		}
		if spec.Effect != EffectNone {
			ct.Effect = capflow.EffectWrite
		}
		if spec.Reads == ReadsPrivate {
			ct.OutputReaders = []string{principalReader, PrincipalRPC}
		}
		switch spec.Egress {
		case EgressFreeText, EgressURL:
			ct.Recipient = capflow.PrincipalWeb
		case EgressResolved:
			ct.Recipient = PrincipalRPC
		case EgressService:
			ct.Recipient = PrincipalService
		}
		if ct.Policy == nil {
			ct.Policy = defaultPlannedPolicy(spec)
		}
		tool := t
		ct.Run = func(ctx context.Context, c *capflow.Call) (any, error) { return pr.call(tool, c) }
		out = append(out, ct)
	}
	return out, nil
}

func defaultPlannedPolicy(spec Spec) capflow.Policy {
	switch spec.Effect {
	case EffectDraft:
		return capflow.RequireTrusted()
	case EffectLocalWrite:
		return capflow.DenyUntrusted()
	case EffectPermission:
		return capflow.ConfirmAlways("this grants a permission")
	}
	return capflow.DefaultPolicy
}

// call runs one tool call through the engine's own call path: the step records, the
// budget and loop guards, the schema check, Decide and the tool. Decide does not see the
// turn's page text here: the policy of the planned turn already judged each argument by
// its sources, which replaces the turn-wide page-text rule. Every other rule of Decide
// (one draft per turn, explain-only, follow-up turns, search first) still applies.
func (pr *plannedRun) call(tool Tool, c *capflow.Call) (any, error) {
	r := pr.r
	if pr.end != nil {
		return nil, errPlannedStop
	}
	args, err := pr.args(tool.Name(), c)
	if err != nil {
		return nil, err
	}
	r.callSeq++
	call := model.Call{ID: fmt.Sprintf("call_%d", r.callSeq), Name: tool.Name(), Args: args}
	// The call is recorded as a model step that names it, so replay pairs it with its
	// result exactly as for a call of the tool loop.
	named := store.TurnStep{N: len(r.steps) + 1, Kind: store.StepModel, StartedMs: r.nowMs(), EndedMs: r.nowMs(),
		Outcome: outcomeCall, Calls: []store.StepCall{{ID: call.ID, Name: call.Name, Args: call.Args}}}
	if err := r.write(func(ctx context.Context) error { return r.e.store.AppendStep(ctx, r.t.ID, named) }); err != nil {
		end := r.failed(CodeHistoryWrite, "The turn could not be recorded, so the tool did not run.", "")
		pr.end = &end
		return nil, errPlannedStop
	}
	if end := r.finishStep(named); end != nil {
		pr.end = end
		return nil, errPlannedStop
	}
	pageText := r.flags.PageText
	r.flags.PageText = false
	var effect, interactiveRan bool
	end := r.callStep(call, false, false, &effect, false, &interactiveRan)
	r.flags.PageText = r.flags.PageText || pageText
	if end != nil {
		pr.end = end
		return nil, errPlannedStop
	}
	last := r.steps[len(r.steps)-1]
	var res Result
	if err := json.Unmarshal([]byte(last.ResultJSON), &res); err != nil {
		return nil, errors.New("the tool's result could not be read")
	}
	// Code and Message are fixed texts written in Go.
	msg := res.Message
	if msg == "" {
		msg = string(res.Status)
	}
	switch res.Status {
	case StatusOK:
	case StatusDenied, StatusNotRun:
		// A rule of the engine refused the call before the tool ran.
		return nil, &capflow.Refused{Code: res.Code, Msg: msg}
	case StatusDeclined:
		return nil, &capflow.Declined{Msg: msg}
	default:
		return nil, fmt.Errorf("%s (%s)", msg, res.Code)
	}
	if len(res.Data) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(res.Data))
	dec.UseNumber()
	var data any
	if err := dec.Decode(&data); err != nil {
		return nil, errors.New("the tool's result could not be read")
	}
	return data, nil
}

// args encodes the planner's arguments as the tool's JSON arguments. A number passed to a
// string parameter, such as an amount, is written as its exact decimal digits.
func (pr *plannedRun) args(name string, c *capflow.Call) (json.RawMessage, error) {
	types := pr.params[name]
	obj := map[string]any{}
	for _, a := range c.Args {
		if a.Value.Kind() == capflow.KindNone {
			continue
		}
		g, err := capflow.GoValue(a.Value)
		if err != nil {
			return nil, err
		}
		obj[a.Name] = jsonArg(g, types[a.Name])
	}
	return json.Marshal(obj)
}

func jsonArg(g any, typ string) any {
	switch v := g.(type) {
	case *big.Int:
		if typ == "string" {
			return v.String()
		}
		return json.Number(v.String())
	case *big.Rat:
		if typ == "string" {
			return capflow.FormatDecimal(v)
		}
		return json.Number(capflow.FormatDecimal(v))
	case []any:
		for i := range v {
			v[i] = jsonArg(v[i], "")
		}
		return v
	case map[string]any:
		for k := range v {
			v[k] = jsonArg(v[k], "")
		}
		return v
	}
	return g
}

// plannedParams reads a tool's object schema into planner parameters, in schema order,
// and the top-level JSON type of each.
func plannedParams(schema json.RawMessage) ([]capflow.Param, map[string]string, error) {
	var s struct {
		Properties json.RawMessage `json:"properties"`
		Required   []string        `json:"required"`
	}
	if err := json.Unmarshal(schema, &s); err != nil {
		return nil, nil, err
	}
	required := map[string]bool{}
	for _, r := range s.Required {
		required[r] = true
	}
	types := map[string]string{}
	var params []capflow.Param
	if len(s.Properties) == 0 {
		return nil, types, nil
	}
	dec := json.NewDecoder(bytes.NewReader(s.Properties))
	if _, err := dec.Token(); err != nil {
		return nil, nil, err
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		name, _ := tok.(string)
		var prop struct {
			Type        string `json:"type"`
			Description string `json:"description"`
			Pattern     string `json:"pattern"`
			Enum        []any  `json:"enum"`
			Items       *struct {
				Type string `json:"type"`
			} `json:"items"`
		}
		if err := dec.Decode(&prop); err != nil {
			return nil, nil, err
		}
		types[name] = prop.Type
		p := capflow.Param{Name: name, Optional: !required[name], Desc: prop.Description}
		switch prop.Type {
		case "string":
			// A string parameter also takes a number, such as an amount, which args writes
			// as its exact decimal digits; the schema check then applies to the text.
			p.Type = capflow.TypeAny
			if p.Desc == "" {
				p.Desc = "text"
			} else {
				p.Desc = "text; " + p.Desc
			}
		case "integer":
			p.Type = capflow.TypeInt
		case "boolean":
			p.Type = capflow.TypeBool
		case "array":
			p.Type = capflow.ListOf(capflow.TypeAny)
			if prop.Items != nil && prop.Items.Type == "string" {
				p.Type = capflow.ListOf(capflow.TypeStr)
			}
		default:
			p.Type = capflow.TypeAny
		}
		if p.Optional {
			p.Type = capflow.OptionalOf(p.Type)
		}
		hint := []string{}
		if len(prop.Enum) > 0 {
			vals := make([]string, len(prop.Enum))
			for i, e := range prop.Enum {
				vals[i] = fmt.Sprint(e)
			}
			hint = append(hint, "one of "+strings.Join(vals, ", "))
		}
		if prop.Pattern != "" {
			hint = append(hint, "matches "+prop.Pattern)
		}
		if len(hint) > 0 {
			if p.Desc != "" {
				p.Desc += "; "
			}
			p.Desc += strings.Join(hint, "; ")
		}
		params = append(params, p)
	}
	return params, types, nil
}
