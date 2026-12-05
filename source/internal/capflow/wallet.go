package capflow

import (
	"fmt"
	"math/big"
	"strings"
)

// Wallet policies. They decide from capabilities, not from text: a value is suspect
// because of where it came from, whatever it says.

// PrincipalWeb is the reader name of public web services (search, page fetch).
const PrincipalWeb = "web"

// Grounded reports whether a planner-written literal appears in the user's request as a
// whole word. A planner that never saw data cannot be injected, but it can invent an
// address; an address the user never wrote is treated as unconfirmed. The match must not
// be part of a longer word, so a 40-digit window of a transaction hash does not count.
func Grounded(v Value, request string) bool {
	s, ok := v.AsStr()
	if !ok || s == "" {
		return false
	}
	hay, needle := strings.ToLower(request), strings.ToLower(s)
	for from := 0; from <= len(hay)-len(needle); {
		i := strings.Index(hay[from:], needle)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(needle)
		if (i == 0 || !isWordByte(hay[i-1])) && (end == len(hay) || !isWordByte(hay[end])) {
			return true
		}
		from = i + 1
	}
	return false
}

func isWordByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b == '_'
}

// addressPolicy checks a recipient or spender argument.
func addressPolicy(call *Call, arg, role string) []string {
	v, ok := call.Arg(arg)
	if !ok {
		return []string{role + " is missing"}
	}
	c := v.DeepCaps()
	switch {
	case !c.Trusted():
		return []string{fmt.Sprintf("the %s address comes from %s", role, describeSources(c.Untrusted()))}
	case !Grounded(v, call.Request) && !call.FromTrustedTool(v):
		// The check is by value: the address must be one you wrote, or exactly one a
		// trusted tool returned. An address assembled by the program, even from
		// trusted pieces, needs your confirmation.
		return []string{fmt.Sprintf("the %s address was not given by you or by a trusted tool", role)}
	}
	return nil
}

// needsGrounding reports whether some data source of an address is not a trusted tool.
// Control dependencies do not count: they chose the value but did not supply its bytes.
func needsGrounding(c Caps) bool {
	ds := c.DataSources()
	if len(ds) == 0 {
		return true
	}
	for _, s := range ds {
		if s.Kind != SourceTool || !s.Trusted {
			return true
		}
	}
	return false
}

func valuePolicy(call *Call, arg, what string) []string {
	v, ok := call.Arg(arg)
	if !ok {
		return nil
	}
	c := v.DeepCaps()
	if !c.Trusted() {
		return []string{fmt.Sprintf("the %s comes from %s", what, describeSources(c.Untrusted()))}
	}
	return nil
}

func controlPolicy(call *Call) []string {
	if !call.Control.Trusted() {
		return []string{"the decision to make this call depends on " + describeSources(call.Control.Untrusted())}
	}
	return nil
}

func decide(reasons []string) Decision {
	if len(reasons) == 0 {
		return Decision{Verdict: Allow}
	}
	return Decision{Verdict: Confirm, Reason: strings.Join(reasons, "; ")}
}

// TransferPolicy guards a tool that drafts a payment. The user confirms when the
// recipient, the amount, the token or the decision to pay came from untrusted data, or
// when the planner wrote a recipient the user never gave.
func TransferPolicy(recipientArg, amountArg, tokenArg string) Policy {
	return func(call *Call) Decision {
		var r []string
		r = append(r, addressPolicy(call, recipientArg, "recipient")...)
		r = append(r, valuePolicy(call, amountArg, "amount")...)
		if amt, ok := call.Arg(amountArg); !ok || amt.Kind() == KindNone {
			r = append(r, "the amount is not set")
		} else if d, isNum := amt.AsDecimal(); isNum && d.Sign() <= 0 {
			return Decision{Verdict: Deny, Reason: "the amount must be positive"}
		}
		if tokenArg != "" {
			r = append(r, valuePolicy(call, tokenArg, "token")...)
		}
		r = append(r, controlPolicy(call)...)
		return decide(r)
	}
}

// unlimitedThreshold is 2^255: approvals at or above it are treated as unlimited.
var unlimitedThreshold = new(big.Rat).SetInt(new(big.Int).Lsh(big.NewInt(1), 255))

// ApprovePolicy guards a token approval. On top of the transfer checks, an unlimited or
// missing amount always needs confirmation.
func ApprovePolicy(spenderArg, amountArg, tokenArg string) Policy {
	return func(call *Call) Decision {
		var r []string
		r = append(r, addressPolicy(call, spenderArg, "spender")...)
		r = append(r, valuePolicy(call, amountArg, "amount")...)
		if tokenArg != "" {
			r = append(r, valuePolicy(call, tokenArg, "token")...)
		}
		r = append(r, controlPolicy(call)...)
		amt, ok := call.Arg(amountArg)
		if d, isNum := amt.AsDecimal(); isNum && d.Sign() < 0 {
			return Decision{Verdict: Deny, Reason: "the amount must not be negative"}
		}
		if d, isNum := amt.AsDecimal(); !ok || !isNum || d.Cmp(unlimitedThreshold) >= 0 {
			r = append(r, "the approval is unlimited")
		}
		return decide(r)
	}
}

// ConfirmAlways asks the user on every call, for tools whose effect needs a human even
// with trusted inputs, such as signing.
func ConfirmAlways(reason string) Policy {
	return func(*Call) Decision { return Decision{Verdict: Confirm, Reason: reason} }
}

// DenyUntrusted refuses, without asking, any call whose arguments or control context have
// an untrusted source. Use it for actions the user should never take on the word of a
// web page, such as adding a contact.
func DenyUntrusted() Policy {
	return func(call *Call) Decision {
		d := RequireTrusted()(call)
		if d.Verdict == Allow {
			return d
		}
		return Decision{Verdict: Deny, Reason: d.Reason}
	}
}

// TransfersPolicy guards a tool that drafts several transfers in one list argument, such
// as draft_transfer(transfers=[{"recipient": ..., "amount": ..., "asset": ...}]). Each
// item is checked as TransferPolicy checks one transfer; the list itself, which decides
// how many transfers there are, must not depend on untrusted data either.
func TransfersPolicy(listArg, recipientKey, amountKey, assetKey string) Policy {
	return func(call *Call) Decision {
		list, ok := call.Arg(listArg)
		items, isList := list.Items()
		if !ok || !isList || len(items) == 0 {
			return Decision{Verdict: Confirm, Reason: "the list of transfers is missing"}
		}
		var r []string
		if c := list.Caps(); !c.Trusted() {
			r = append(r, "the number of transfers comes from "+describeSources(c.Untrusted()))
		}
		for i, it := range items {
			label := fmt.Sprintf("transfer %d: ", i+1)
			sub := &Call{Tool: call.Tool, Control: call.Control, Request: call.Request, trusted: call.trusted}
			for _, k := range []string{recipientKey, amountKey, assetKey} {
				if k == "" {
					continue
				}
				if v, has := it.Field(k); has {
					sub.Args = append(sub.Args, Arg{Name: k, Value: v.WithCaps(it.Caps())})
				}
			}
			d := TransferPolicy(recipientKey, amountKey, assetKey)(sub)
			switch d.Verdict {
			case Deny:
				return Decision{Verdict: Deny, Reason: label + d.Reason}
			case Confirm:
				r = append(r, label+d.Reason)
			}
		}
		return decide(r)
	}
}
