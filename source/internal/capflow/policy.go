package capflow

import (
	"context"
	"fmt"
	"strings"
)

// Verdict is a policy answer.
type Verdict int

const (
	Allow Verdict = iota
	// Confirm asks the user, who sees each argument with its sources. No Confirmer, or a
	// "no", denies the call.
	Confirm
	Deny
)

func (v Verdict) String() string {
	switch v {
	case Allow:
		return "allow"
	case Confirm:
		return "confirm"
	}
	return "deny"
}

// Decision is the result of a policy. Reason is shown to the user and to the P-LLM, so a
// policy writes it from argument names and source kinds only, never from values.
type Decision struct {
	Verdict Verdict
	Reason  string
}

// Policy decides one tool call. It must be pure: it reads the call and returns.
type Policy func(call *Call) Decision

// Confirmer asks the user about a call that a policy flagged.
type Confirmer interface {
	Confirm(ctx context.Context, c Confirmation) (bool, error)
}

// ConfirmerFunc adapts a function to Confirmer.
type ConfirmerFunc func(ctx context.Context, c Confirmation) (bool, error)

func (f ConfirmerFunc) Confirm(ctx context.Context, c Confirmation) (bool, error) {
	return f(ctx, c)
}

// Confirmation is what the user sees: the tool, the reason, and every argument with its
// value and sources. The user may read every value.
type Confirmation struct {
	Tool    string
	Reason  string
	Args    []ConfirmArg
	Control []Source
}

// ConfirmArg is one argument as the user sees it.
type ConfirmArg struct {
	Name    string
	Display string
	Sources []Source
}

func newConfirmation(call *Call, reason string) Confirmation {
	c := Confirmation{Tool: call.Tool.Name, Reason: reason, Control: call.Control.Sources()}
	for _, a := range call.Args {
		c.Args = append(c.Args, ConfirmArg{Name: a.Name, Display: a.Value.Repr(), Sources: a.Value.DeepCaps().Sources()})
	}
	return c
}

// DefaultPolicy applies to a tool with no Policy of its own. A read is allowed. A write is
// allowed only when every argument and the control context are trusted; otherwise the
// user confirms.
func DefaultPolicy(call *Call) Decision {
	if call.Tool.Effect == EffectRead {
		return Decision{Verdict: Allow}
	}
	return RequireTrusted()(call)
}

// RequireTrusted asks the user to confirm when any named argument (all arguments when
// none are named) or the control context has an untrusted source.
func RequireTrusted(names ...string) Policy {
	return func(call *Call) Decision {
		ns := names
		if len(ns) == 0 {
			for _, a := range call.Args {
				ns = append(ns, a.Name)
			}
		}
		var bad []string
		for _, n := range ns {
			v, _ := call.Arg(n)
			if !v.DeepCaps().Trusted() {
				bad = append(bad, fmt.Sprintf("%s comes from %s", n, describeSources(v.DeepCaps().Untrusted())))
			}
		}
		if !call.Control.Trusted() {
			bad = append(bad, "the call depends on a decision made from "+describeSources(call.Control.Untrusted()))
		}
		if len(bad) == 0 {
			return Decision{Verdict: Allow}
		}
		return Decision{Verdict: Confirm, Reason: strings.Join(bad, "; ")}
	}
}

// All combines policies: the strictest verdict wins and reasons are joined.
func All(ps ...Policy) Policy {
	return func(call *Call) Decision {
		out := Decision{Verdict: Allow}
		var reasons []string
		for _, p := range ps {
			d := p(call)
			if d.Verdict > out.Verdict {
				out.Verdict = d.Verdict
			}
			if d.Verdict != Allow && d.Reason != "" {
				reasons = append(reasons, d.Reason)
			}
		}
		out.Reason = strings.Join(reasons, "; ")
		return out
	}
}

func describeSources(ss []Source) string {
	if len(ss) == 0 {
		return "an untrusted source"
	}
	parts := make([]string, len(ss))
	for i, s := range ss {
		switch {
		case s.Kind == SourceTool:
			parts[i] = "the result of " + s.Name
		case s.Kind == SourceQLLM:
			parts[i] = "the AI assistant reading untrusted data"
		default:
			parts[i] = string(s.Kind)
		}
	}
	return strings.Join(parts, ", ")
}

// checkReaders enforces confidentiality before a call reaches its tool: the recipient
// must be allowed to read every argument and the control context.
func checkReaders(call *Call) *Error {
	r := call.Tool.Recipient
	if r == "" {
		return nil
	}
	for _, a := range call.Args {
		if !a.Value.DeepCaps().CanRead(r) {
			return &Error{Type: "PolicyDeniedError", Msg: fmt.Sprintf("argument %s of %s holds data that %s may not read", a.Name, call.Tool.Name, r)}
		}
	}
	if !call.Control.CanRead(r) {
		return &Error{Type: "PolicyDeniedError", Msg: fmt.Sprintf("the call to %s depends on data that %s may not read", call.Tool.Name, r)}
	}
	return nil
}
