package capflow

import (
	"errors"
	"fmt"
	"strings"
)

// callTool binds arguments, enforces readers, runs the tool's policy, asks the user when
// the policy says so, runs the tool, and tags the result.
func (in *Interp) callTool(t *Tool, args []Value, kw []kwarg) (Value, error) {
	rec := CallRecord{Tool: t.Name}
	bound, err := in.bindArgs(t, args, kw)
	if err != nil {
		return None, err
	}
	call := &Call{Tool: t, Args: bound, Control: in.ctl, Request: in.cfg.Request, trusted: in.trustedStrings}
	// Readers, policies and the confirmation each walk the arguments a few times.
	argVals := make([]Value, len(bound))
	for i, a := range bound {
		argVals[i] = a.Value
	}
	in.charge(8 * countNodes(argVals...))

	// Confidentiality: no policy can send data to a recipient that may not read it.
	if rerr := checkReaders(call); rerr != nil {
		rec.Decision = Decision{Verdict: Deny, Reason: rerr.Msg}
		in.calls = append(in.calls, rec)
		return None, rerr
	}

	policy := t.Policy
	if policy == nil {
		policy = DefaultPolicy
	}
	d := policy(call)
	rec.Decision = d
	switch d.Verdict {
	case Deny:
		in.calls = append(in.calls, rec)
		return None, &Error{Type: "PolicyDeniedError", Msg: fmt.Sprintf("%s was refused: %s", t.Name, d.Reason)}
	case Confirm:
		ok := false
		if in.cfg.Confirmer != nil {
			conf := newConfirmation(call, d.Reason)
			for _, a := range conf.Args {
				in.chargeBytes(len(a.Display))
			}
			var cerr error
			ok, cerr = in.cfg.Confirmer.Confirm(in.ctx, conf)
			if cerr != nil {
				rec.Err = cerr.Error()
				in.calls = append(in.calls, rec)
				return None, &Error{Type: "PolicyDeniedError", Msg: fmt.Sprintf("%s was not confirmed: the confirmation failed", t.Name)}
			}
		}
		if !ok {
			in.calls = append(in.calls, rec)
			return None, &Error{Type: "PolicyDeniedError", Msg: fmt.Sprintf("the user declined %s: %s", t.Name, d.Reason)}
		}
		rec.Confirmed = true
	}

	out, runErr := t.Run(in.ctx, call)
	// A rule outside the layer refused the call before the tool ran, or the user declined
	// it in the tool's own dialog. Neither depends on the tool's data, only on the control
	// context that reached the call.
	var refused *Refused
	var declined *Declined
	switch {
	case errors.As(runErr, &declined):
		rec.Err = "declined"
		in.calls = append(in.calls, rec)
		return None, &Error{Type: "PolicyDeniedError", Msg: fmt.Sprintf("you declined %s: %s", t.Name, declined.Msg)}
	case errors.As(runErr, &refused):
		rec.Err = "refused: " + refused.Code
		in.calls = append(in.calls, rec)
		in.mayRaise(in.ctl)
		return None, &Error{Type: "ToolRefused", Msg: fmt.Sprintf("%s was refused by the rule %s: %s", t.Name, refused.Code, refused.Msg), Caps: in.ctl}
	}
	rec.Ran = true
	// The result's bytes come from the tool. The arguments chose what the tool returned,
	// so they are control dependencies of the result, like the control context.
	resCaps := NewCaps([]Source{{Kind: SourceTool, Name: t.Name, Trusted: t.TrustedOutput}}, t.OutputReaders)
	for _, a := range bound {
		ac := in.deep(a.Value)
		if t.ArgsOnlySelect {
			ac = ac.AsControl()
		}
		resCaps = resCaps.Union(ac)
	}
	resCaps = resCaps.Union(in.ctl)
	// Whether the tool failed depends on its own data: later statements run only
	// because it did not.
	in.mayRaise(resCaps)
	if runErr != nil {
		rec.Err = runErr.Error()
		in.calls = append(in.calls, rec)
		// Error text from a tool may quote what it read, so it carries the result caps.
		return None, &Error{Type: "ToolError", Msg: fmt.Sprintf("%s failed: %v", t.Name, runErr), Caps: resCaps}
	}
	in.calls = append(in.calls, rec)
	v, cerr := ToValue(out)
	if cerr != nil {
		return None, &Error{Type: "ToolError", Msg: fmt.Sprintf("%s returned an unsupported value", t.Name)}
	}
	// A tool author can build a cyclic Value; every walk in the interpreter assumes
	// none exist, so a cyclic result is refused before anything walks it.
	if cyclic(v, map[any]bool{}, map[any]bool{}) {
		return None, &Error{Type: "ToolError", Msg: fmt.Sprintf("%s returned a value that contains itself", t.Name)}
	}
	in.charge(countNodes(v))
	if t.Returns != nil && !t.Returns.check(v) {
		return None, &Error{Type: "ToolError", Msg: fmt.Sprintf("%s returned a value that is not %s", t.Name, t.Returns), Caps: resCaps}
	}
	res := in.withCapsDeep(v, resCaps, map[any]Value{})
	in.recordTrusted(res, map[any]bool{})
	return res, nil
}

// recordTrusted remembers every string in v whose bytes came only from trusted tools.
func (in *Interp) recordTrusted(v Value, seen map[any]bool) {
	in.charge(1)
	switch v.kind {
	case KindStr:
		c := v.Caps()
		if c.Trusted() && !needsGrounding(c) && len(v.s) <= 256 {
			in.trustedStrings[strings.ToLower(v.s)] = true
		}
	case KindList, KindTuple:
		if seen[v.list] {
			return
		}
		seen[v.list] = true
		for _, it := range v.list.items {
			in.recordTrusted(it, seen)
		}
	case KindDict:
		if seen[v.dict] {
			return
		}
		seen[v.dict] = true
		for _, h := range v.dict.order {
			in.recordTrusted(v.dict.vals[h], seen)
		}
	case KindRecord:
		if seen[v.rec] {
			return
		}
		seen[v.rec] = true
		for _, f := range v.rec.Fields {
			in.recordTrusted(v.rec.Vals[f], seen)
		}
	}
}

// cyclic reports whether v reaches itself. onPath holds the containers on the current
// path; done holds containers already checked.
func cyclic(v Value, onPath, done map[any]bool) bool {
	var key any
	var kids []Value
	switch v.kind {
	case KindList, KindTuple:
		key, kids = v.list, v.list.items
	case KindDict:
		key = v.dict
		for _, h := range v.dict.order {
			kids = append(kids, v.dict.keys[h], v.dict.vals[h])
		}
	case KindRecord:
		key = v.rec
		for _, f := range v.rec.Fields {
			kids = append(kids, v.rec.Vals[f])
		}
	default:
		return false
	}
	if onPath[key] {
		return true
	}
	if done[key] {
		return false
	}
	onPath[key] = true
	for _, k := range kids {
		if cyclic(k, onPath, done) {
			return true
		}
	}
	delete(onPath, key)
	done[key] = true
	return false
}

func (in *Interp) bindArgs(t *Tool, args []Value, kw []kwarg) ([]Arg, error) {
	if len(args) > len(t.Params) {
		return nil, errorf("TypeError", Caps{}, "%s() takes %d arguments, got %d", t.Name, len(t.Params), len(args))
	}
	vals := map[string]Value{}
	for i, a := range args {
		vals[t.Params[i].Name] = a
	}
	for _, k := range kw {
		found := false
		for _, p := range t.Params {
			if p.Name == k.name {
				found = true
			}
		}
		if !found {
			return nil, errorf("TypeError", Caps{}, "%s() got an unexpected keyword argument '%s'", t.Name, k.name)
		}
		if _, dup := vals[k.name]; dup {
			return nil, errorf("TypeError", Caps{}, "%s() got multiple values for argument '%s'", t.Name, k.name)
		}
		vals[k.name] = k.val
	}
	out := make([]Arg, 0, len(t.Params))
	for _, p := range t.Params {
		v, ok := vals[p.Name]
		if !ok {
			if !p.Optional {
				return nil, errorf("TypeError", Caps{}, "%s() missing required argument '%s'", t.Name, p.Name)
			}
			v = None.WithCaps(CodeCaps)
		}
		if v.kind == KindNone && p.Optional {
			out = append(out, Arg{Name: p.Name, Value: v})
			continue
		}
		if !p.Type.check(v) {
			return nil, errorf("TypeError", in.deep(v), "%s() argument '%s' must be %s, not %s", t.Name, p.Name, p.Type, v.TypeName())
		}
		out = append(out, Arg{Name: p.Name, Value: v})
	}
	return out, nil
}

// Refused is returned by Tool.Run when a rule outside this layer refused the call before
// the tool ran, such as the app's one-draft-per-turn rule. Code and Msg are fixed texts
// written in Go, so the planner may read them and adapt its plan.
type Refused struct{ Code, Msg string }

func (e *Refused) Error() string { return "refused: " + e.Code }

// Declined is returned by Tool.Run when the user declined the call in the tool's own
// dialog. Like a declined policy confirmation, it ends the request.
type Declined struct{ Msg string }

func (e *Declined) Error() string { return "declined" }
