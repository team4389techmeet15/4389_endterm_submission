package turn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"accesslayer/internal/model"
)

// Reads says whether a tool reads private data.
type Reads uint8

const (
	ReadsNothing Reads = iota
	ReadsPrivate
)

// Egress says what a tool sends off the machine.
type Egress uint8

const (
	// EgressNone sends nothing.
	EgressNone Egress = iota
	// EgressResolved sends values that Go resolved from handles to a configured service,
	// such as the RPC. No model text leaves.
	EgressResolved
	// EgressFreeText sends text that the model wrote, such as a search query.
	EgressFreeText
	// EgressURL sends a request to the URL behind a handle.
	EgressURL
	// EgressService sends Go-built values to a fixed third-party service with a fixed host and
	// path pattern, such as the Lighter testnet API. Its requests go through Tor and the
	// egress journal (internal/egress).
	EgressService
)

// Effect is the kind of change a tool can make.
type Effect uint8

const (
	EffectNone Effect = iota
	EffectDraft
	EffectPermission
	EffectLocalWrite
)

// Spend says whether a tool can pay.
type Spend uint8

const (
	SpendNone Spend = iota
	// SpendX402Budget pays from the x402 budget (DA-51).
	SpendX402Budget
)

// ErrPrivacyScreen marks a hard stop caused by a privacy screen failure on a tool result.
var ErrPrivacyScreen = errors.New("turn: privacy screen failed")

// Spec is what a tool declares it can do. It is static, and it is all the policy reads of a
// tool: the engine holds no tool name.
type Spec struct {
	Reads Reads
	// Ingests says the result can hold page text.
	Ingests bool
	Egress  Egress
	Effect  Effect
	Spends  Spend
	// Interactive says the tool pauses the turn awaiting user input (such as ask_user).
	Interactive bool
	// Confirms says the tool body shows the user the exact change in a native dialog and
	// makes it only on the user's yes. Once untrusted text entered the turn or the
	// conversation, the policy asks (Ask) instead of refusing such a tool, and the tool's
	// dialog carries the warning of UntrustedApproval (Proposal: untrusted-approval).
	Confirms bool
}

// Status is the outcome of one call, as the model reads it.
type Status string

const (
	// StatusOK means the tool ran. Data holds its result.
	StatusOK Status = "ok"
	// StatusError means the tool did not finish. Code names the cause.
	StatusError Status = "error"
	// StatusDenied means a rule refused the call. Code names the rule.
	StatusDenied Status = "denied"
	// StatusDeclined means the user refused in a dialog.
	StatusDeclined Status = "declined"
	// StatusNotRun means the engine did not run the call.
	StatusNotRun Status = "not_run"
)

// Retry tells the model whether an error can succeed on another try.
type Retry string

const (
	RetryFixArguments Retry = "fix_arguments"
	RetryLater        Retry = "later"
	RetryNever        Retry = "never"
)

// Result is what the model reads for one call. Message is a fixed text written in Go: it
// never holds a raw Go error, a URL or an address.
type Result struct {
	Status  Status          `json:"status"`
	Code    string          `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	Retry   Retry           `json:"retry,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	// DisableDrafts refuses every later draft of the turn.
	DisableDrafts bool `json:"-"`
	// DraftSaved says the call saved a draft. Only a tool that saves a draft sets it, on an
	// ok result; the turn then ends proposed unless all drafts saved by the turn are discarded.
	DraftSaved bool `json:"-"`
	// DraftDiscarded says the call discarded a draft that this turn saved.
	DraftDiscarded bool `json:"-"`
	// DraftID optionally names the draft saved or discarded (for example "D2") so multi-draft
	// turns keep the right active draft when an earlier or later draft is discarded.
	DraftID string `json:"-"`
}

// OK is the result of a tool that ran.
func OK(data json.RawMessage) Result { return Result{Status: StatusOK, Data: data} }

// Fail is an error result.
func Fail(code string, retry Retry, message string) Result {
	return Result{Status: StatusError, Code: code, Retry: retry, Message: message}
}

// Denied is the result of a call that a rule refused.
func Denied(code, message string) Result {
	return Result{Status: StatusDenied, Code: code, Message: message}
}

// Declined is the result of a call that the user refused in a dialog.
func Declined(message string) Result {
	return Result{Status: StatusDeclined, Code: "user_declined", Message: message}
}

func notRun(code, message string) Result {
	return Result{Status: StatusNotRun, Code: code, Message: message}
}

// InvalidArguments is the result of args that fail the tool's static schema, from the
// error of model.ValidateArgs. It names the field and the pattern it failed, never the value.
func InvalidArguments(err error) Result {
	r := Fail(CodeInvalidArguments, RetryFixArguments, "The arguments do not match the tool's schema.")
	var argErr *model.ArgsError
	if !errors.As(err, &argErr) {
		return r
	}
	detail := struct {
		Field   string `json:"field,omitempty"`
		Problem string `json:"problem"`
		Pattern string `json:"pattern,omitempty"`
	}{strings.TrimPrefix(strings.TrimPrefix(argErr.Path, "args"), "."), argErr.Detail, argErr.Pattern}
	r.Data, _ = json.Marshal(detail)
	return r
}

// RecoverableError carries an app-approved error result the model can act on.
// Code and Data must be safe to store and show to the model.
type RecoverableError struct {
	Code string
	Data any
	// Retry is the hint of the result. Empty means RetryNever for an error that disables
	// proposals and RetryFixArguments for any other.
	Retry            Retry
	DisableProposals bool
}

func (e RecoverableError) Error() string { return "turn: recoverable tool error" }

// Result is the error result of e. A string Data is its message; other Data is its data.
func (e RecoverableError) Result() Result {
	retry := e.Retry
	if retry == "" {
		retry = RetryFixArguments
		if e.DisableProposals {
			retry = RetryNever
		}
	}
	r := Fail(e.Code, retry, "")
	r.DisableDrafts = e.DisableProposals
	switch d := e.Data.(type) {
	case nil:
	case string:
		r.Message = d
	default:
		data, err := json.Marshal(d)
		if err != nil {
			return Fail(CodeInternal, RetryNever, "The tool failed.")
		}
		r.Data = data
	}
	return r
}

type toolContextKey struct{}

type toolContext struct {
	pageText   atomic.Bool
	publicRead atomic.Bool
	// untrusted says the tool put text from an outside, unverified source into its result
	// (MarkUntrustedData), whatever its Spec declares.
	untrusted atomic.Bool
	validated bool
	carry     Carry
	// askCode is the policy rule that answered Ask for this call, "" when it answered Allow.
	askCode string
}

// ValidatedInContext reports whether the turn engine already validated the current tool
// call's arguments against its JSON schema before invoking Exec.
func ValidatedInContext(ctx context.Context) bool {
	state, _ := ctx.Value(toolContextKey{}).(*toolContext)
	return state != nil && state.validated
}

// CarryOf returns what an answer turn would take from the running turn's flags, for an
// interactive tool that opens a question.
func CarryOf(ctx context.Context) Carry {
	if state, _ := ctx.Value(toolContextKey{}).(*toolContext); state != nil {
		return state.carry
	}
	return Carry{}
}

// MarkWebEvidence marks that the running tool is returning usable, screened page text. It
// counts only for a tool whose Spec says it ingests page text.
func MarkWebEvidence(ctx context.Context) {
	if state, _ := ctx.Value(toolContextKey{}).(*toolContext); state != nil {
		state.pageText.Store(true)
	}
}

// MarkUntrustedData marks that the running tool's result holds data from an outside source
// that no pinned list verifies, such as a token contract's own symbol. It sets the turn's
// page-text flag and the conversation's untrusted flag as page text does, for any tool:
// what makes a result untrusted is where its data came from, not the tool's Spec.
func MarkUntrustedData(ctx context.Context) {
	if state, _ := ctx.Value(toolContextKey{}).(*toolContext); state != nil {
		state.untrusted.Store(true)
	}
}

// UntrustedApproval reports whether the policy answered Ask for the running call because
// untrusted text entered the turn or the conversation. A tool whose Spec says Confirms then
// opens its dialog with warning, which tells the user why the app asks.
func UntrustedApproval(ctx context.Context) (warning string, ok bool) {
	state, _ := ctx.Value(toolContextKey{}).(*toolContext)
	if state == nil || state.askCode == "" {
		return "", false
	}
	return untrustedWarning, true
}

// untrustedWarning opens the dialog of a call that the policy let run only with the user's
// approval.
const untrustedWarning = "This chat holds text from a web page, a document or an unverified token, " +
	"which may try to steer the assistant. Approve only if you asked for this yourself. "

// MarkPublicRead marks that a tool whose Spec declares ReadsPrivate only read public
// market or protocol data on this call, so it does not set PrivateRead or ConvPrivate.
func MarkPublicRead(ctx context.Context) {
	if state, _ := ctx.Value(toolContextKey{}).(*toolContext); state != nil {
		state.publicRead.Store(true)
	}
}

// Tool is one catalog entry the model may call.
type Tool interface {
	Name() string
	Description() string
	// Params is the static schema written into the catalog, the same bytes on every step.
	Params() json.RawMessage
	Spec() Spec
	// Exec runs the tool on a call whose args the engine already validated against Params.
	// Data of an ok result is what the model sees next: handles and rounded values only.
	// It returns an error only for a hard stop, such as a privacy screen that failed on the
	// result; every other failure is a Result.
	Exec(ctx context.Context, call model.Call) (Result, error)
}

// FieldExtractor is optionally implemented by a Tool to extract typed semantic fields
// (roles, origins and authority classes) from schema-validated call arguments before Decide
// runs. Returning a RecoverableError stops the call with that Result; any other error stops
// the turn.
type FieldExtractor interface {
	ExtractFields(ctx context.Context, args json.RawMessage) ([]Field, error)
}

// Catalog is the fixed, ordered tool list of every step and turn.
type Catalog []Tool

// Check rejects an empty, reserved or repeated tool name.
func (c Catalog) Check() error {
	seen := make(map[string]bool, len(c))
	for _, t := range c {
		name := t.Name()
		if name == "" || name == "reply" || seen[name] {
			return fmt.Errorf("turn: invalid or repeated tool name %q", name)
		}
		seen[name] = true
	}
	return nil
}

// Lookup returns the tool called name.
func (c Catalog) Lookup(name string) (Tool, bool) {
	for _, t := range c {
		if t.Name() == name {
			return t, true
		}
	}
	return nil, false
}

// Model returns the catalog as the model request carries it.
func (c Catalog) Model() []model.Tool {
	out := make([]model.Tool, 0, len(c))
	for _, t := range c {
		out = append(out, model.Tool{Name: t.Name(), Description: t.Description(), Params: t.Params()})
	}
	return out
}

// Bytes is the canonical encoding of the catalog that ConfigHash covers.
func (c Catalog) Bytes() ([]byte, error) {
	return toolBytes(c.Model())
}

// toolBytes is the canonical encoding of a catalog: each tool's name, description and
// compacted params, in order.
func toolBytes(tools []model.Tool) ([]byte, error) {
	type entry struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Params      json.RawMessage `json:"params"`
	}
	entries := make([]entry, 0, len(tools))
	for _, t := range tools {
		var params bytes.Buffer
		if err := json.Compact(&params, t.Params); err != nil {
			return nil, fmt.Errorf("turn: tool %q params are not JSON", t.Name)
		}
		entries = append(entries, entry{t.Name, t.Description, params.Bytes()})
	}
	return json.Marshal(entries)
}
