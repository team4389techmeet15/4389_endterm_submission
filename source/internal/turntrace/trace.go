// Package turntrace builds the trace of one chat turn from its stored rows. The Trace tab of
// the app and cmd/inspect share it, so the two cannot disagree
// (docs/design/observability-replay.md, Section 5).
//
// Build is pure. Its structural output holds IDs, codes written by Go, counters, durations,
// byte counts, and the tool and property names of the turn's catalog. It never holds a value
// that a user, a model, a provider or a web page wrote. Model-view data is added only on
// request, and the result of a tool that ingests page text is never added.
package turntrace

import "accesslayer/internal/turn"

// SchemaVersion is the version of the TurnTrace JSON.
const SchemaVersion = 1

// Kind is the kind of a TurnTrace JSON object.
const Kind = "turn_trace"

// Values of TurnTrace.Content.
const (
	ContentStructural = "structural"
	ContentModelView  = "model_view"
)

// Placeholders for a value that the output does not print.
const (
	// Other replaces a code or tool name that fails the token rule, and a value outside its
	// closed list.
	Other = "(other)"
	// Unknown replaces a tool name that the turn's catalog does not hold.
	Unknown = "(unknown)"
)

// Classes of a signal, in the order that decides the class of a turn (spec Section 5.3).
const (
	ClassHarness  = "harness"
	ClassProvider = "provider"
	ClassModel    = "model"
	ClassPolicy   = "policy"
	ClassTool     = "tool"
	ClassUser     = "user"
	// ClassNone is the class of a turn with no signal.
	ClassNone = "none"
)

// Codes of the signals that no stored code names.
const (
	// CodeConfigUnverified: the config snapshot does not hash to its key.
	CodeConfigUnverified = "config_unverified"
	// CodePrefixBreak: a request broke the prefix of the request before it with no expected
	// reason.
	CodePrefixBreak = "prefix_break"
	// CodeRetried: the adapter retried a model call before its first byte.
	CodeRetried = "retried"
	// CodeFinishLength: the model's answer stopped at the output limit.
	CodeFinishLength = "finish_length"
)

// Expected reasons of a prefix break (spec Section 4.5).
const (
	BreakBudgetNotice    = "budget_notice"
	BreakTaintedPrior    = "tainted_prior"
	BreakUnfinishedPrior = "unfinished_prior"
	// BreakConfigChanged: the previous turn ran with another config hash, so its system
	// prompt, catalog, wire or destination differed.
	BreakConfigChanged = "config_changed"
)

// Values of Diagnosis.Recovery.
const (
	RecoveryRecovered = "recovered"
	RecoveryRepeated  = "repeated"
	RecoveryMovedOn   = "moved_on"
	RecoveryStalled   = "stalled"
)

// TurnTrace is the trace of one turn. Its JSON field order is the struct order.
//
// A string field is empty when its value is unknown or does not apply. A number or a flag
// that can be unknown is a pointer and is null when unknown, so a measured zero stays apart
// from a value that nobody measured.
type TurnTrace struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	// Content is ContentStructural, or ContentModelView when ModelView is set.
	Content string `json:"content"`
	Turn    Turn   `json:"turn"`
	// Events are the kinds of the app events that the turn's user message carries, and
	// FollowUps the kinds of the follow-ups that a follow-up turn claimed, each in the order Go
	// recorded them. The text of an event is never part of a trace.
	Events    []string `json:"events,omitempty"`
	FollowUps []string `json:"follow_ups,omitempty"`
	// Draft is the shape of the call draft that the turn saved, nil for none.
	Draft     *DraftShape `json:"draft,omitempty"`
	Config    Config      `json:"config"`
	Totals    Totals      `json:"totals"`
	Steps     []Step      `json:"steps"`
	Egress    []Egress    `json:"egress"`
	Mandates  Mandates    `json:"mandates"`
	Diagnosis Diagnosis   `json:"diagnosis"`
	// ModelView is set only when Options ask for model-view data.
	ModelView *ModelView `json:"model_view,omitempty"`
}

// DraftShape is a content-free view of a call draft (review C20): the action, the decoded
// kind of each call, and how many expected effects of each sort it carries. It holds no
// amount, token or address.
type DraftShape struct {
	Action  string   `json:"action"`
	ChainID uint64   `json:"chain_id"`
	Calls   []string `json:"calls"`
	Effects Effects  `json:"effects"`
}

// Effects counts the expected effects of a call draft.
type Effects struct {
	Credits      int  `json:"credits"`
	Debits       int  `json:"debits"`
	Views        int  `json:"views"`
	NativeDebit  bool `json:"native_debit"`
	NativeCredit bool `json:"native_credit"`
}

// Turn holds the turns row and the turn_diagnostics row. A turn from before migration 26
// has no diagnostics row: Diagnostics is false and the fields from that row are empty or
// null.
type Turn struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	TurnSeq        int    `json:"turn_seq"`
	State          string `json:"state"`
	OutcomeCode    string `json:"outcome_code"`
	CreatedAtMs    int64  `json:"created_at_ms"`
	// WallMs is the time from the start of the turn to its final write, null for a turn that
	// did not finish.
	WallMs        *int64 `json:"wall_ms"`
	TriggerKind   string `json:"trigger_kind"`
	PrivacyMode   string `json:"privacy_mode"`
	ProfileName   string `json:"profile_name"`
	BuildRevision string `json:"build_revision"`
	ExplainOnly   *bool  `json:"explain_only"`
	// Stream says the model calls streamed; a call that does not stream measures no ttft_ms.
	Stream        *bool    `json:"stream"`
	Budgets       *Budgets `json:"budgets"`
	IngressMs     *int64   `json:"ingress_ms"`
	ScreenMs      *int64   `json:"screen_ms"`
	ProbeCountEnd *int     `json:"probe_count_end"`
	Diagnostics   bool     `json:"diagnostics"`
}

// Budgets are the step and call budgets of a turn.
type Budgets struct {
	MaxModelSteps   int `json:"max_model_steps"`
	MaxToolCalls    int `json:"max_tool_calls"`
	MaxCallsPerStep int `json:"max_calls_per_step"`
}

// Config is the configuration that shaped every request of the turn. ModelID, Wire,
// Verified and Tools come from the config snapshot and are empty or null without one.
type Config struct {
	ConfigHash string `json:"config_hash"`
	ModelID    string `json:"model_id"`
	Wire       string `json:"wire"`
	// Verified says the snapshot hashes to the turn's config hash (turn.ConfigHashOf).
	Verified *bool `json:"verified"`
	// Tools counts the tools of the snapshot's catalog.
	Tools *int `json:"tools"`
}

// Totals add up the steps of the turn and the egress rows of its scope. A token, byte or
// retry total is null when no step measured it. The phase times count every egress row of
// the scope, with overlapping requests merged.
type Totals struct {
	ModelSteps        int  `json:"model_steps"`
	ToolCalls         int  `json:"tool_calls"`
	PromptTokens      int  `json:"prompt_tokens"`
	OutputTokens      int  `json:"output_tokens"`
	CacheReadTokens   *int `json:"cache_read_tokens"`
	PrefixReusedBytes *int `json:"prefix_reused_bytes"`
	RequestBytes      *int `json:"request_bytes"`
	// PrefixReuseRatio is the reused bytes over the request bytes of the model steps that
	// measured both, rounded to four decimals.
	PrefixReuseRatio *float64 `json:"prefix_reuse_ratio"`
	Retries          *int     `json:"retries"`
	DetectorMs       int64    `json:"detector_ms"`
	RPCMs            int64    `json:"rpc_ms"`
	ENSMs            int64    `json:"ens_ms"`
	SimMs            int64    `json:"sim_ms"`
	WebMs            int64    `json:"web_ms"`
	ModelMs          int64    `json:"model_ms"`
}

// Step is one turn_steps row. ModelStep is set for a model or repair step and ToolStep for a
// tool step.
type Step struct {
	N    int    `json:"n"`
	Kind string `json:"kind"`
	// TMs is the start of the step as an offset from the start of the turn.
	TMs int64 `json:"t_ms"`
	// WallMs is null for a step that did not end.
	WallMs  *int64 `json:"wall_ms"`
	Outcome string `json:"outcome"`
	Code    string `json:"code"`
	// Signal is the class of the step's first signal, or empty.
	Signal    string     `json:"signal"`
	ModelStep *ModelStep `json:"model_step,omitempty"`
	ToolStep  *ToolStep  `json:"tool_step,omitempty"`
}

// ModelStep holds what a model step measured.
type ModelStep struct {
	TTFTMs            *int64 `json:"ttft_ms"`
	RetryCount        *int   `json:"retry_count"`
	FinishReason      string `json:"finish_reason"`
	PromptTokens      int    `json:"prompt_tokens"`
	OutputTokens      int    `json:"output_tokens"`
	CacheReadTokens   *int   `json:"cache_read_tokens"`
	RequestBytes      *int   `json:"request_bytes"`
	PrefixReusedBytes *int   `json:"prefix_reused_bytes"`
	PrefixBreakIndex  *int   `json:"prefix_break_index"`
	// PrefixBreakReason is one of the Break values for an expected break, else empty. An
	// unexpected break also has a signal with CodePrefixBreak.
	PrefixBreakReason string      `json:"prefix_break_reason"`
	Calls             []CallShape `json:"calls"`
}

// CallShape is one call of a model step.
type CallShape struct {
	Tool      string    `json:"tool"`
	ArgsShape ArgsShape `json:"args_shape"`
}

// ToolStep holds one call, its result and the gates it passed. The phase times are the wall
// time that egress requests covered in the step's window, null for a step that did not end.
type ToolStep struct {
	Tool      string    `json:"tool"`
	ArgsShape ArgsShape `json:"args_shape"`
	// Result is null for a step with no stored result.
	Result *Result `json:"result"`
	// Policy is null for a step with no stored trace, such as one from before migration 26.
	Policy     *turn.PolicyTrace `json:"policy"`
	RPCMs      *int64            `json:"rpc_ms"`
	SimMs      *int64            `json:"sim_ms"`
	ENSMs      *int64            `json:"ens_ms"`
	WebMs      *int64            `json:"web_ms"`
	DetectorMs *int64            `json:"detector_ms"`
}

// ArgsShape is a content-free view of a call's arguments (spec Section 5.2).
type ArgsShape struct {
	// NotAnObject says the arguments are not a JSON object.
	NotAnObject bool `json:"not_an_object"`
	// Keys holds one class for each top-level key that the tool's schema defines:
	// handle:<KIND>, enum:<value>, number, bool, null, string(<n>), array(<n>) or object.
	Keys map[string]string `json:"keys"`
	// UnknownKeys counts the top-level keys that the schema does not define. Without a
	// schema, every key is unknown.
	UnknownKeys int `json:"unknown_keys"`
}

// Result is the structural view of a tool result. Field and Problem are set only for the
// code invalid_arguments.
type Result struct {
	Status string `json:"status"`
	Code   string `json:"code"`
	Retry  string `json:"retry"`
	// DataBytes is the byte length of the result's data.
	DataBytes int `json:"data_bytes"`
	// Field is the schema field that failed, or Other when a segment of it is not a property
	// name of the schema or an array index.
	Field string `json:"field"`
	// Problem is the fixed phrase of the schema test, or Other.
	Problem string `json:"problem"`
}

// Egress adds up the egress rows of one purpose and destination class.
type Egress struct {
	Purpose string `json:"purpose"`
	// Class is local, remote, forwarding, or unknown for a row from before migration 11.
	Class        string         `json:"class"`
	Attempts     int            `json:"attempts"`
	RequestBytes int64          `json:"request_bytes"`
	Outcomes     map[string]int `json:"outcomes"`
	// RawValueCount adds up the raw addresses and raw hashes that the journal counted in the
	// requests. Null when no row counted them: the journal counts them for model requests.
	RawValueCount *int `json:"raw_value_count"`
}

// Mandates count the mandate entries of the turn by kind.
type Mandates struct {
	Asked    int `json:"asked"`
	Approved int `json:"approved"`
	Signed   int `json:"signed"`
}

// Diagnosis classifies the turn by the codes Go wrote (spec Section 5.3).
type Diagnosis struct {
	// Class is the first class in table order that has a signal, or ClassNone.
	Class   string   `json:"class"`
	Signals []Signal `json:"signals"`
	// FirstFailureStep is the step of the first signal of a step, null when no step has one.
	FirstFailureStep *int `json:"first_failure_step"`
	// Recovery is what followed the first signal of a tool step, one of the Recovery values,
	// or empty when no such signal exists or none of the values applies.
	Recovery string `json:"recovery"`
}

// Signal is one failure signal.
type Signal struct {
	// Step is null for a signal of the whole turn.
	Step *int `json:"step"`
	// Tool is set for a signal of a tool step.
	Tool  string `json:"tool"`
	Code  string `json:"code"`
	Class string `json:"class"`
}

// ModelView is what the model received or wrote. UserText and Environment are what the
// model received for the user message. AssistantText and Steps are set only with
// StepContent.
type ModelView struct {
	UserText      string     `json:"user_text"`
	Environment   string     `json:"environment"`
	AssistantText string     `json:"assistant_text,omitempty"`
	Steps         []StepView `json:"steps,omitempty"`
}

// StepView is the model-view data of one step. A tool step's result is shown only when its
// stored trace names the tool's Spec and the Spec does not ingest page text; otherwise
// ResultWithheld is set.
type StepView struct {
	N              int        `json:"n"`
	Text           string     `json:"text,omitempty"`
	Calls          []CallView `json:"calls,omitempty"`
	Args           string     `json:"args,omitempty"`
	Result         string     `json:"result,omitempty"`
	ResultWithheld bool       `json:"result_withheld,omitempty"`
}

// CallView is one call of a model step with its arguments.
type CallView struct {
	Tool string `json:"tool"`
	Args string `json:"args"`
}
