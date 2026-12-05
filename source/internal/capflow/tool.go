package capflow

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strings"
)

// Effect says whether a tool changes state.
type Effect int

const (
	// EffectRead tools change nothing.
	EffectRead Effect = iota
	// EffectWrite tools change state: draft a transaction, save a contact, send a message.
	EffectWrite
)

// Param is one tool parameter.
type Param struct {
	Name     string
	Type     *TypeSpec
	Desc     string
	Optional bool
}

// Tool is one function the program may call.
type Tool struct {
	Name        string
	Description string
	Params      []Param
	Returns     *TypeSpec
	ReturnDesc  string
	Effect      Effect
	// TrustedOutput says the result is data the user controls (own address book, own
	// balances). Web pages, documents and data written by others on chain are untrusted.
	TrustedOutput bool
	// ArgsOnlySelect declares that the arguments only choose which data the tool
	// returns (a contact name, a token symbol) and never appear in the result's bytes.
	// The arguments are then control dependencies of the result. Without it they are
	// data sources, so a tool that echoes or normalizes its input cannot turn a
	// planner-written address into trusted tool data.
	ArgsOnlySelect bool
	// OutputReaders restricts who may read the result. nil means public.
	OutputReaders []string
	// Recipient names the principal that receives the arguments when the tool runs, for
	// example "web" for a search engine. Empty means the arguments stay on this computer.
	// The interpreter refuses a call whose arguments, or whose control context, the
	// recipient may not read. No policy can override this.
	Recipient string
	// Policy decides each call. nil uses DefaultPolicy.
	Policy Policy
	// Run executes the call. It returns a Value or plain Go data (see ToValue).
	Run func(ctx context.Context, call *Call) (any, error)
}

// Signature renders the tool as a Python stub for the P-LLM prompt.
func (t *Tool) Signature() string {
	var b strings.Builder
	b.WriteString("def " + t.Name + "(")
	for i, p := range t.Params {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(p.Name + ": " + p.Type.String())
		if p.Optional {
			b.WriteString(" = None")
		}
	}
	ret := "None"
	if t.Returns != nil {
		ret = t.Returns.String()
	}
	b.WriteString(") -> " + ret + ":\n")
	b.WriteString("    \"\"\"" + t.Description)
	for _, p := range t.Params {
		if p.Desc != "" {
			b.WriteString("\n    " + p.Name + ": " + p.Desc)
		}
	}
	if t.ReturnDesc != "" {
		b.WriteString("\n    Returns: " + t.ReturnDesc)
	}
	b.WriteString("\"\"\"\n")
	return b.String()
}

// Arg is one bound argument.
type Arg struct {
	Name  string
	Value Value
}

// Call is one tool call presented to a policy and to the tool.
type Call struct {
	Tool *Tool
	Args []Arg
	// Control holds the capabilities of the control context: the conditions and loop
	// iterables the call depends on.
	Control Caps
	// Request is the user's request text, so a policy can check that a literal the
	// planner wrote (an address) appears in what the user said.
	Request string
	// trusted holds the strings that trusted tools returned (see FromTrustedTool).
	trusted map[string]bool
}

// FromTrustedTool reports whether v is exactly a string that a trusted tool returned
// earlier in this request, with bytes that came only from trusted tools. Building a
// string out of pieces of trusted output does not count.
func (c *Call) FromTrustedTool(v Value) bool {
	s, ok := v.AsStr()
	return ok && c.trusted[strings.ToLower(s)]
}

// Arg returns the named argument.
func (c *Call) Arg(name string) (Value, bool) {
	for _, a := range c.Args {
		if a.Name == name {
			return a.Value, true
		}
	}
	return None, false
}

// ArgCaps returns the capabilities of the named argument, including every element and
// the control context.
func (c *Call) ArgCaps(name string) Caps {
	v, _ := c.Arg(name)
	return v.DeepCaps().Union(c.Control)
}

// ToValue converts plain Go data returned by a tool into a Value with no caps.
// Accepted: Value, nil, bool, string, int, int64, uint64, *big.Int, *big.Rat, []any,
// []string, map[string]any (keys sorted) and *Record.
func ToValue(x any) (Value, error) { return toValue(x, 0) }

// maxToValueDepth bounds nesting in tool results, which also stops a cyclic []any.
const maxToValueDepth = 64

func toValue(x any, depth int) (Value, error) {
	if depth > maxToValueDepth {
		return None, fmt.Errorf("capflow: value is nested too deeply")
	}
	switch v := x.(type) {
	case Value:
		return v, nil
	case nil:
		return None, nil
	case bool:
		return Bool(v), nil
	case string:
		return Str(v), nil
	case int:
		return Int64(int64(v)), nil
	case int64:
		return Int64(v), nil
	case uint64:
		return Int(new(big.Int).SetUint64(v)), nil
	case *big.Int:
		return Int(v), nil
	case *big.Rat:
		return Decimal(v), nil
	case json.Number:
		// JSON from a tool result: an integer becomes an int, anything else an exact decimal.
		if i, ok := new(big.Int).SetString(v.String(), 10); ok {
			if i.BitLen() > maxIntBits {
				return None, fmt.Errorf("capflow: number is too large")
			}
			return Int(i), nil
		}
		d, err := parseNumber(v.String())
		if err != nil {
			return None, fmt.Errorf("capflow: invalid number")
		}
		return d, nil
	case []string:
		items := make([]Value, len(v))
		for i, s := range v {
			items[i] = Str(s)
		}
		return List(items), nil
	case []any:
		items := make([]Value, len(v))
		for i, e := range v {
			it, err := toValue(e, depth+1)
			if err != nil {
				return None, err
			}
			items[i] = it
		}
		return List(items), nil
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		vals := map[string]Value{}
		for _, k := range keys {
			it, err := toValue(v[k], depth+1)
			if err != nil {
				return None, err
			}
			vals[k] = it
		}
		return Dict(keys, vals), nil
	case *Record:
		return Value{kind: KindRecord, rec: v}, nil
	}
	return None, fmt.Errorf("capflow: cannot convert %T to a value", x)
}

// NewRecord builds an instance of c from field values given as Go data.
func NewRecord(c *Class, fields map[string]any) (*Record, error) {
	rec := &Record{Class: c, Vals: map[string]Value{}}
	for _, f := range c.Fields {
		raw, ok := fields[f.Name]
		if !ok && !f.Type.Optional {
			return nil, fmt.Errorf("capflow: %s.%s is missing", c.Name, f.Name)
		}
		v, err := ToValue(raw)
		if err != nil {
			return nil, err
		}
		if !f.Type.check(v) {
			return nil, fmt.Errorf("capflow: %s.%s is not %s", c.Name, f.Name, f.Type)
		}
		rec.Fields = append(rec.Fields, f.Name)
		rec.Vals[f.Name] = v
	}
	return rec, nil
}

// withCapsDeep returns v with c added to v and every element it holds. Lists, dicts and
// records are copied once each, keeping shared structure shared, so caps added here never
// leak into another value and the work is linear in distinct containers.
func (in *Interp) withCapsDeep(v Value, c Caps, memo map[any]Value) Value {
	in.charge(1)
	switch v.kind {
	case KindList, KindTuple:
		if done, ok := memo[v.list]; ok {
			return Value{kind: done.kind, list: done.list, caps: v.caps.Union(c)}
		}
		lo := &listObj{caps: v.list.caps.Union(c)}
		out := Value{kind: v.kind, list: lo, caps: v.caps.Union(c)}
		memo[v.list] = out
		lo.items = make([]Value, len(v.list.items))
		for i, it := range v.list.items {
			lo.items[i] = in.withCapsDeep(it, c, memo)
		}
		return out
	case KindDict:
		if done, ok := memo[v.dict]; ok {
			return Value{kind: KindDict, dict: done.dict, caps: v.caps.Union(c)}
		}
		d := &dictObj{keys: map[string]Value{}, vals: map[string]Value{}, caps: v.dict.caps.Union(c)}
		out := Value{kind: KindDict, dict: d, caps: v.caps.Union(c)}
		memo[v.dict] = out
		for _, h := range v.dict.order {
			d.order = append(d.order, h)
			d.keys[h] = in.withCapsDeep(v.dict.keys[h], c, memo)
			d.vals[h] = in.withCapsDeep(v.dict.vals[h], c, memo)
		}
		return out
	case KindRecord:
		if done, ok := memo[v.rec]; ok {
			return Value{kind: KindRecord, rec: done.rec, caps: v.caps.Union(c)}
		}
		rec := &Record{Class: v.rec.Class, Fields: v.rec.Fields, Vals: map[string]Value{}}
		out := Value{kind: KindRecord, rec: rec, caps: v.caps.Union(c)}
		memo[v.rec] = out
		for _, f := range v.rec.Fields {
			rec.Vals[f] = in.withCapsDeep(v.rec.Vals[f], c, memo)
		}
		return out
	}
	return v.WithCaps(c)
}

// GoValue converts v to plain Go data for a tool's JSON arguments: nil, bool, string,
// *big.Int, *big.Rat, []any, or map[string]any for a dict with string keys and for a
// record. Any other value is refused. v is never cyclic (checkNoCycle, cyclic).
func GoValue(v Value) (any, error) {
	switch v.kind {
	case KindNone:
		return nil, nil
	case KindBool:
		return v.b, nil
	case KindStr:
		return v.s, nil
	case KindInt:
		return new(big.Int).Set(v.i), nil
	case KindDecimal:
		return new(big.Rat).Set(v.d), nil
	case KindList, KindTuple:
		out := make([]any, len(v.list.items))
		for i, it := range v.list.items {
			g, err := GoValue(it)
			if err != nil {
				return nil, err
			}
			out[i] = g
		}
		return out, nil
	case KindDict:
		out := make(map[string]any, len(v.dict.order))
		for _, h := range v.dict.order {
			k := v.dict.keys[h]
			if k.kind != KindStr {
				return nil, fmt.Errorf("capflow: dict keys must be strings")
			}
			g, err := GoValue(v.dict.vals[h])
			if err != nil {
				return nil, err
			}
			out[k.s] = g
		}
		return out, nil
	case KindRecord:
		out := make(map[string]any, len(v.rec.Fields))
		for _, f := range v.rec.Fields {
			g, err := GoValue(v.rec.Vals[f])
			if err != nil {
				return nil, err
			}
			out[f] = g
		}
		return out, nil
	}
	return nil, fmt.Errorf("capflow: a %s cannot be a tool argument", v.TypeName())
}

// FormatDecimal renders an exact decimal without exponent, as the interpreter prints it
// but without a trailing ".0" for whole numbers.
func FormatDecimal(d *big.Rat) string {
	if d.IsInt() {
		return d.Num().String()
	}
	return formatDecimal(d)
}
