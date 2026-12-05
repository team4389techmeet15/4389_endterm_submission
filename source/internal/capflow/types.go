package capflow

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
)

// Error is a program error. Type is a Python-style class name. Caps holds the
// capabilities of the data the error depends on: when they are untrusted, Sanitized hides
// Msg from the P-LLM, because an error message is a channel from data to the planner.
type Error struct {
	Type string
	Msg  string
	Line int
	Caps Caps
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("line %d: %s: %s", e.Line, e.Type, e.Msg)
	}
	return e.Type + ": " + e.Msg
}

// PrincipalPlanner is the reader name of the planner model.
const PrincipalPlanner = "planner"

// Sanitized is the text the planner may see: SanitizedFor(PrincipalPlanner).
func (e *Error) Sanitized() string { return e.SanitizedFor(PrincipalPlanner) }

// SanitizedFor is the text that principal may see. The message is shown only when the
// data it depends on is trusted and readable by principal: an error message is a channel
// from data to the planner, for injected text and for private values alike.
func (e *Error) SanitizedFor(principal string) string {
	msg := e.Msg
	switch {
	case !e.Caps.Trusted():
		msg = "details hidden because they depend on untrusted data"
	case !e.Caps.CanRead(principal):
		msg = "details hidden because they depend on private data"
	}
	if e.Line > 0 {
		return fmt.Sprintf("line %d: %s: %s", e.Line, e.Type, msg)
	}
	return e.Type + ": " + msg
}

func errorf(typ string, caps Caps, format string, a ...any) *Error {
	return &Error{Type: typ, Msg: fmt.Sprintf(format, a...), Caps: caps}
}

// TypeKind is the kind of a declared type.
type TypeKind int

const (
	TAny TypeKind = iota
	TStr
	TInt
	TFloat
	TBool
	TAddress
	TList
	TDict
	TClass
	TNone
)

// TypeSpec is a type used in class fields and tool parameters.
type TypeSpec struct {
	Kind     TypeKind
	Elem     *TypeSpec // TList element, TDict value
	Class    *Class
	Optional bool
}

func (t *TypeSpec) String() string {
	var s string
	switch t.Kind {
	case TStr:
		s = "str"
	case TInt:
		s = "int"
	case TFloat:
		s = "float"
	case TBool:
		s = "bool"
	case TAddress:
		s = "Address"
	case TList:
		s = "list[" + t.Elem.String() + "]"
	case TDict:
		s = "dict[str, " + t.Elem.String() + "]"
	case TClass:
		s = t.Class.Name
	case TNone:
		s = "None"
	default:
		s = "Any"
	}
	if t.Optional {
		s += " | None"
	}
	return s
}

// Convenience type specs for tool declarations.
var (
	TypeStr     = &TypeSpec{Kind: TStr}
	TypeInt     = &TypeSpec{Kind: TInt}
	TypeFloat   = &TypeSpec{Kind: TFloat}
	TypeBool    = &TypeSpec{Kind: TBool}
	TypeAddress = &TypeSpec{Kind: TAddress}
	TypeAny     = &TypeSpec{Kind: TAny}
	TypeNone    = &TypeSpec{Kind: TNone}
)

// ListOf returns list[elem].
func ListOf(elem *TypeSpec) *TypeSpec { return &TypeSpec{Kind: TList, Elem: elem} }

// OptionalOf returns t | None.
func OptionalOf(t *TypeSpec) *TypeSpec {
	c := *t
	c.Optional = true
	return &c
}

// ClassOf returns the type of instances of c.
func ClassOf(c *Class) *TypeSpec { return &TypeSpec{Kind: TClass, Class: c} }

// Class is a declared record type: by the program (a Q-LLM output schema) or by the host
// (a tool result type).
type Class struct {
	Name   string
	Doc    string
	Fields []Field
}

// Field is one class field.
type Field struct {
	Name string
	Type *TypeSpec
	Desc string
}

// Signature renders the class as Python source for the P-LLM prompt.
func (c *Class) Signature() string {
	var b strings.Builder
	b.WriteString("class " + c.Name + "(BaseModel):\n")
	if c.Doc != "" {
		b.WriteString("    \"\"\"" + c.Doc + "\"\"\"\n")
	}
	for _, f := range c.Fields {
		b.WriteString("    " + f.Name + ": " + f.Type.String())
		if f.Desc != "" {
			b.WriteString("  # " + f.Desc)
		}
		b.WriteString("\n")
	}
	return b.String()
}

var (
	addressRe = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	decimalRe = `^-?[0-9]{1,78}(\.[0-9]{1,78})?$`
)

// Limits of Q-LLM output schemas.
const (
	schemaMaxStr   = 4000
	schemaMaxItems = 64
	schemaMaxDepth = 6
)

// HaveEnoughInfoField is added to every Q-LLM output schema. When the Q-LLM sets it to
// false, the call fails with NotEnoughInformationError and no field values leak.
const HaveEnoughInfoField = "have_enough_information"

// jsonSchema returns the schema of t in the subset that model.ValidateArgs accepts.
// Optional types are expressed by leaving the field out of "required".
func (t *TypeSpec) jsonSchema(depth int) (map[string]any, error) {
	if depth > schemaMaxDepth {
		return nil, fmt.Errorf("schema is nested too deeply")
	}
	switch t.Kind {
	case TStr:
		return map[string]any{"type": "string", "maxLength": schemaMaxStr}, nil
	case TAddress:
		return map[string]any{"type": "string", "pattern": addressRe.String(), "maxLength": 42}, nil
	case TFloat:
		return map[string]any{"type": "string", "pattern": decimalRe, "maxLength": 160}, nil
	case TInt:
		return map[string]any{"type": "integer"}, nil
	case TBool:
		return map[string]any{"type": "boolean"}, nil
	case TList:
		items, err := t.Elem.jsonSchema(depth + 1)
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "array", "items": items, "maxItems": schemaMaxItems}, nil
	case TClass:
		return t.Class.objectSchema(depth+1, false)
	}
	return nil, fmt.Errorf("type %s cannot be produced by the AI assistant; use str, int, float, bool, Address, list[...] or a class", t)
}

func (c *Class) objectSchema(depth int, top bool) (map[string]any, error) {
	props := map[string]any{}
	required := []string{}
	for _, f := range c.Fields {
		s, err := f.Type.jsonSchema(depth)
		if err != nil {
			return nil, fmt.Errorf("field %s.%s: %w", c.Name, f.Name, err)
		}
		props[f.Name] = s
		if !f.Type.Optional {
			required = append(required, f.Name)
		}
	}
	if top {
		props[HaveEnoughInfoField] = map[string]any{"type": "boolean"}
		required = append([]string{HaveEnoughInfoField}, required...)
	}
	return map[string]any{
		"type": "object", "properties": props, "required": required, "additionalProperties": false,
	}, nil
}

// maxSchemaNodes bounds the size of a Q-LLM output schema. Classes are inlined at every
// use, so nested classes multiply; the limit is on the expanded size.
const maxSchemaNodes = 2000

// schemaNodes counts the nodes of c's expanded schema, stopping once the count passes
// limit.
func (c *Class) schemaNodes(limit int) int {
	n := 1
	for _, f := range c.Fields {
		n += f.Type.schemaNodes(limit - n)
		if n > limit {
			return n
		}
	}
	return n
}

func (t *TypeSpec) schemaNodes(limit int) int {
	if limit <= 0 {
		return 1
	}
	switch t.Kind {
	case TList, TDict:
		return 1 + t.Elem.schemaNodes(limit-1)
	case TClass:
		return t.Class.schemaNodes(limit)
	}
	return 1
}

// OutputSchema returns the JSON schema the Q-LLM must answer in for class c.
func (c *Class) OutputSchema() (json.RawMessage, error) {
	if c.schemaNodes(maxSchemaNodes+1) > maxSchemaNodes {
		return nil, fmt.Errorf("schema of %s is too large", c.Name)
	}
	s, err := c.objectSchema(0, true)
	if err != nil {
		return nil, err
	}
	return json.Marshal(s)
}

// decodeJSON converts decoded JSON (from encoding/json with UseNumber) into a Value of
// type t, with caps on every node.
func (t *TypeSpec) decodeJSON(raw any, caps Caps, path string) (Value, error) {
	if raw == nil {
		if t.Optional || t.Kind == TNone || t.Kind == TAny {
			return None.WithCaps(caps), nil
		}
		return None, fmt.Errorf("%s: missing value", path)
	}
	switch t.Kind {
	case TStr, TAddress:
		s, ok := raw.(string)
		if !ok {
			return None, fmt.Errorf("%s: expected a string", path)
		}
		if t.Kind == TAddress && !addressRe.MatchString(s) {
			return None, fmt.Errorf("%s: not an address", path)
		}
		if len(s) > schemaMaxStr*4 {
			return None, fmt.Errorf("%s: string is too long", path)
		}
		return Str(s).WithCaps(caps), nil
	case TFloat:
		s, ok := raw.(string)
		if !ok {
			if n, isNum := raw.(json.Number); isNum {
				s = n.String()
			} else {
				return None, fmt.Errorf("%s: expected a decimal", path)
			}
		}
		v, err := parseNumber(s)
		if err != nil {
			return None, fmt.Errorf("%s: invalid decimal", path)
		}
		if v.kind == KindInt {
			v = Value{kind: KindDecimal, d: new(big.Rat).SetInt(v.i)}
		}
		return v.WithCaps(caps), nil
	case TInt:
		n, ok := raw.(json.Number)
		if !ok {
			return None, fmt.Errorf("%s: expected an integer", path)
		}
		if len(n.String()) > 2500 {
			return None, fmt.Errorf("%s: integer is too large", path)
		}
		i, ok := new(big.Int).SetString(n.String(), 10)
		if !ok || i.BitLen() > maxIntBits {
			return None, fmt.Errorf("%s: expected an integer", path)
		}
		return Int(i).WithCaps(caps), nil
	case TBool:
		b, ok := raw.(bool)
		if !ok {
			return None, fmt.Errorf("%s: expected a boolean", path)
		}
		return Bool(b).WithCaps(caps), nil
	case TList:
		arr, ok := raw.([]any)
		if !ok {
			return None, fmt.Errorf("%s: expected a list", path)
		}
		if len(arr) > schemaMaxItems {
			return None, fmt.Errorf("%s: too many items", path)
		}
		items := make([]Value, len(arr))
		for i, a := range arr {
			v, err := t.Elem.decodeJSON(a, caps, fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return None, err
			}
			items[i] = v
		}
		return List(items).WithCaps(caps), nil
	case TClass:
		obj, ok := raw.(map[string]any)
		if !ok {
			return None, fmt.Errorf("%s: expected an object", path)
		}
		rec := &Record{Class: t.Class, Vals: map[string]Value{}}
		for _, f := range t.Class.Fields {
			fv, err := f.Type.decodeJSON(obj[f.Name], caps, path+"."+f.Name)
			if err != nil {
				return None, err
			}
			rec.Fields = append(rec.Fields, f.Name)
			rec.Vals[f.Name] = fv
		}
		return Value{kind: KindRecord, rec: rec, caps: caps}, nil
	}
	return None, fmt.Errorf("%s: unsupported type %s", path, t)
}

// check reports whether v fits t, for tool arguments.
func (t *TypeSpec) check(v Value) bool {
	if v.kind == KindNone {
		return t.Optional || t.Kind == TNone || t.Kind == TAny
	}
	switch t.Kind {
	case TAny:
		return true
	case TStr:
		return v.kind == KindStr
	case TAddress:
		return v.kind == KindStr && addressRe.MatchString(v.s)
	case TInt:
		return v.kind == KindInt
	case TFloat:
		return v.kind == KindInt || v.kind == KindDecimal
	case TBool:
		return v.kind == KindBool
	case TList:
		if v.kind != KindList && v.kind != KindTuple {
			return false
		}
		for _, it := range v.list.items {
			if !t.Elem.check(it) {
				return false
			}
		}
		return true
	case TDict:
		if v.kind != KindDict {
			return false
		}
		for _, h := range v.dict.order {
			if !t.Elem.check(v.dict.vals[h]) {
				return false
			}
		}
		return true
	case TClass:
		return v.kind == KindRecord && v.rec.Class == t.Class
	}
	return false
}
