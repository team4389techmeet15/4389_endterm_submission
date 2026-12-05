package turn

import (
	"encoding/json"

	"accesslayer/internal/store"
)

// Gates of a PolicyTrace, in the order the engine checks a call.
const (
	// GateGuard: the engine stopped the call before the schema test.
	GateGuard = "guard"
	// GateSchema: the arguments failed the static schema.
	GateSchema = "schema"
	// GatePolicy: Decide answered other than Allow.
	GatePolicy = "policy"
	// GateTool: every gate passed and the tool ran.
	GateTool = "tool"
)

const (
	policyTraceVersion = 1
	// traceOther replaces a value outside the closed list of its field.
	traceOther = "other"
	// maxPolicyTraceBytes is the CHECK of step_diagnostics.policy_trace_json. A longer trace
	// is not stored.
	maxPolicyTraceBytes = 4096
)

// PolicyTrace is what each gate read for one tool call and which gate decided. It holds no
// tool name, argument, result or message text: every string in it is a constant of this
// package, or a top-level property name of the called tool's static schema.
type PolicyTrace struct {
	V          int          `json:"v"`
	Known      bool         `json:"known"`
	Spec       *SpecTrace   `json:"spec,omitempty"`
	Gate       string       `json:"gate"`
	Rule       string       `json:"rule,omitempty"`
	Ran        bool         `json:"ran"`
	PublicRead bool         `json:"public_read,omitempty"`
	Counters   Counters     `json:"counters"`
	Policy     *PolicyInput `json:"policy,omitempty"`
	FlagsAfter FlagsTrace   `json:"flags_after"`
}

// SpecTrace is the Spec of a known tool.
type SpecTrace struct {
	Reads       string `json:"reads"`
	Ingests     bool   `json:"ingests"`
	Egress      string `json:"egress"`
	Effect      string `json:"effect"`
	Spends      string `json:"spends"`
	Interactive bool   `json:"interactive"`
	// Confirms is omitted when false, so traces stored before it existed read the same.
	Confirms bool `json:"confirms,omitempty"`
}

// Counters are the loop state that the guards read, before the call.
type Counters struct {
	ModelSteps     int  `json:"model_steps"`
	ToolCalls      int  `json:"tool_calls"`
	RepeatCount    int  `json:"repeat_count"`
	FailStreak     int  `json:"fail_streak"`
	EffectLatched  bool `json:"effect_latched"`
	HasInteractive bool `json:"has_interactive"`
	InteractiveRan bool `json:"interactive_ran"`
	OverCap        bool `json:"over_cap"`
	LastStep       bool `json:"last_step"`
}

// PolicyInput is what Decide read and what it answered.
type PolicyInput struct {
	Fields      []FieldTrace `json:"fields"`
	FlagsBefore FlagsTrace   `json:"flags_before"`
	TurnKind    string       `json:"turn_kind"`
	ExplainOnly bool         `json:"explain_only"`
	Answer      string       `json:"answer"`
	Code        string       `json:"code,omitempty"`
}

// FlagsTrace holds the turn and sticky conversation flags that Decide reads. Traces stored
// before newer flags existed lack their keys, which decode as false or 0.
type FlagsTrace struct {
	PageText      bool `json:"page_text"`
	WebCall       bool `json:"web_call"`
	PrivateRead   bool `json:"private_read"`
	Drafted       bool `json:"drafted"`
	ActiveDrafts  int  `json:"active_drafts,omitempty"`
	DraftsOff     bool `json:"drafts_off"`
	Diagnose      bool `json:"diagnose"`
	ConvPrivate   bool `json:"conv_private,omitempty"`
	ConvUntrusted bool `json:"conv_untrusted,omitempty"`
}

// FieldTrace is one Field that Decide read.
type FieldTrace struct {
	Name           string `json:"name"`
	Role           string `json:"role"`
	Kind           string `json:"kind"`
	Origin         string `json:"origin"`
	Authority      string `json:"authority,omitempty"`
	InRequest      bool   `json:"in_request"`
	RequestHasKind bool   `json:"request_has_kind"`
}

// Name is the name of a turn kind, as the diagnostics record it.
func (k TurnKind) Name() string {
	switch k {
	case TurnUser:
		return "user"
	case TurnAnswer:
		return "answer"
	case TurnEvent:
		return "event"
	}
	return traceOther
}

// KindOf is the turn kind whose Name is name. ok is false for any other string.
func KindOf(name string) (TurnKind, bool) {
	for _, k := range []TurnKind{TurnUser, TurnAnswer, TurnEvent} {
		if k.Name() == name {
			return k, true
		}
	}
	return 0, false
}

// SpecsJSON encodes the static Spec of every tool in c as a JSON object from tool name to
// SpecTrace. It holds closed capability strings and booleans only.
func (c Catalog) SpecsJSON() ([]byte, error) {
	m := make(map[string]*SpecTrace, len(c))
	for _, t := range c {
		m[t.Name()] = specTrace(t.Spec())
	}
	return json.Marshal(m)
}

func specTrace(s Spec) *SpecTrace {
	t := &SpecTrace{Reads: traceOther, Ingests: s.Ingests, Egress: traceOther, Effect: traceOther, Spends: traceOther, Interactive: s.Interactive, Confirms: s.Confirms}
	switch s.Reads {
	case ReadsNothing:
		t.Reads = "nothing"
	case ReadsPrivate:
		t.Reads = "private"
	}
	switch s.Egress {
	case EgressNone:
		t.Egress = "none"
	case EgressResolved:
		t.Egress = "resolved"
	case EgressFreeText:
		t.Egress = "free_text"
	case EgressURL:
		t.Egress = "url"
	case EgressService:
		t.Egress = "service"
	}
	switch s.Effect {
	case EffectNone:
		t.Effect = "none"
	case EffectDraft:
		t.Effect = "draft"
	case EffectPermission:
		t.Effect = "permission"
	case EffectLocalWrite:
		t.Effect = "local_write"
	}
	switch s.Spends {
	case SpendNone:
		t.Spends = "none"
	case SpendX402Budget:
		t.Spends = "x402_budget"
	}
	return t
}

func flagsTrace(f Flags) FlagsTrace {
	return FlagsTrace{
		PageText:      f.PageText,
		WebCall:       f.WebCall,
		PrivateRead:   f.PrivateRead,
		Drafted:       f.Drafted,
		ActiveDrafts:  f.ActiveDrafts,
		DraftsOff:     f.DraftsOff,
		Diagnose:      f.Diagnose,
		ConvPrivate:   f.ConvPrivate,
		ConvUntrusted: f.ConvUntrusted,
	}
}

func answerName(a Answer) string {
	switch a {
	case Allow:
		return "allow"
	case Ask:
		return "ask"
	case Deny:
		return "deny"
	}
	return traceOther
}

// traceCodes are the codes a trace may name: the engine's guard and schema codes and the
// codes of Decide.
var traceCodes = map[string]bool{
	CodeBudgetEnded: true, CodeTooManyCalls: true, CodeUnknownTool: true, CodeEffectWithInteractive: true,
	CodeOneEffect: true, CodeOneInteractive: true, CodeToolPaused: true, CodeRepeatedCall: true,
	CodeInvalidArguments: true,
	CodePageTextInTurn:   true, CodeDraftsOffInTurn: true, CodeSearchNotFirst: true,
	CodeDraftInTurn: true, CodeExplainOnly: true, CodeQuestionDraft: true, CodeQuestionPage: true, CodeEventTurn: true,
	CodeTrifectaEgress: true, CodeUntrustedWrite: true, CodeUntrustedPermission: true, CodeRecipientNotInRequest: true,
}

// traceCode is code when a trace may name it, "" for none, and traceOther for any other.
func traceCode(code string) string {
	if code == "" || traceCodes[code] {
		return code
	}
	return traceOther
}

var traceRoles = map[FieldRole]bool{
	RoleRecipient: true, RoleSpender: true, RoleDelegate: true, RoleAmount: true, RoleAsset: true, RoleTarget: true, RoleURL: true,
}

// traceKinds is empty because ValueKind has no constants yet, so every kind is written as
// traceOther. Add each ValueKind constant here when it is declared.
var traceKinds = map[ValueKind]bool{}

// traceOrigins are the closed origins recorded in PolicyTrace.
var traceOrigins = map[Origin]bool{
	OriginUser: true, OriginSaved: true, OriginChain: true, OriginPage: true, OriginDerived: true,
	OriginModel: true, OriginDocument: true, OriginPublicContract: true,
}

var traceAuthorities = map[AuthorityClass]bool{
	AuthUser: true, AuthProtocol: true, AuthUntrusted: true,
}

// traceValue is v when list holds it, else traceOther.
func traceValue[T ~string](v T, list map[T]bool) string {
	if list[v] {
		return string(v)
	}
	return traceOther
}

// policyInput is what Decide read and answered for a call of the tool whose static schema is
// params. A field name is kept only when it is a top-level property of that schema.
func policyInput(params json.RawMessage, fields []Field, flags Flags, kind TurnKind, explainOnly bool, d Decision) *PolicyInput {
	in := &PolicyInput{
		Fields:      make([]FieldTrace, 0, len(fields)),
		FlagsBefore: flagsTrace(flags),
		TurnKind:    kind.Name(),
		ExplainOnly: explainOnly,
		Answer:      answerName(d.Answer),
		Code:        traceCode(d.Code),
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if len(fields) > 0 {
		_ = json.Unmarshal(params, &schema)
	}
	for _, f := range fields {
		name := traceOther
		if _, ok := schema.Properties[f.Name]; ok {
			name = f.Name
		}
		authority := ""
		if f.Authority != "" {
			authority = traceValue(f.Authority, traceAuthorities)
		}
		in.Fields = append(in.Fields, FieldTrace{
			Name: name, Role: traceValue(f.Role, traceRoles), Kind: traceValue(f.Kind, traceKinds), Origin: traceValue(f.Origin, traceOrigins),
			Authority: authority, InRequest: f.InRequest, RequestHasKind: f.RequestHasKind,
		})
	}
	return in
}

// diagnostics is the step_diagnostics row of a tool step: its trace, or no row when the trace
// does not fit the column.
func (t *PolicyTrace) diagnostics() *store.StepDiagnostics {
	b, err := json.Marshal(t)
	if err != nil || len(b) > maxPolicyTraceBytes {
		return nil
	}
	return &store.StepDiagnostics{PolicyTraceJSON: string(b)}
}
