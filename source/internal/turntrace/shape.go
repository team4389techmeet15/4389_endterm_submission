package turntrace

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// catalog is the tool list of a turn: the catalog of its config snapshot, as Catalog.Bytes
// encodes it, or without a snapshot the names its steps show the catalog held.
type catalog struct {
	// schemas maps each tool name to its params schema, nil when the schema does not parse.
	schemas map[string]*schema
	// count is the number of tools, nil when the catalog does not parse.
	count *int
	// known is set only without a snapshot: the tool names that a step proves the catalog
	// held.
	known map[string]bool
}

// newCatalog parses the catalog of snap. Without a snapshot it knows no schema, and a tool
// name only when a tool step of that name proves the catalog held it: its trace says the
// tool is known, or its outcome is ok, which only a tool that ran returns. Any other code
// proves nothing: the budget and call-cap guards answer before the catalog lookup, and a
// step that ends on the context keeps the name the model wrote.
func newCatalog(snap *store.ConfigSnapshot, steps []store.TurnStep, traces map[int]*turn.PolicyTrace) *catalog {
	if snap == nil {
		c := &catalog{known: map[string]bool{}}
		for _, st := range steps {
			if st.Kind != store.StepTool {
				continue
			}
			if tr := traces[st.N]; tr != nil && tr.Known || st.Outcome == string(turn.StatusOK) {
				c.known[st.Tool] = true
			}
		}
		return c
	}
	c := &catalog{schemas: map[string]*schema{}}
	var entries []struct {
		Name   string          `json:"name"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal([]byte(snap.CatalogJSON), &entries) != nil {
		return c
	}
	n := len(entries)
	c.count = &n
	for _, e := range entries {
		var s *schema
		if json.Unmarshal(e.Params, &s) != nil {
			s = nil
		}
		c.schemas[e.Name] = s
	}
	return c
}

// toolName is how a trace prints a tool name (spec 2.2 rule 7): the name through the token
// rule when the catalog holds it, else Unknown.
func (c *catalog) toolName(name string) string {
	held := c.known[name]
	if c.known == nil {
		_, held = c.schemas[name]
	}
	if !held {
		return Unknown
	}
	return token(name)
}

// stepToolName is how a trace prints the tool of a tool step: Unknown when the engine did
// not find it in the catalog.
func (c *catalog) stepToolName(st store.TurnStep) string {
	if st.Code == turn.CodeUnknownTool {
		return Unknown
	}
	return c.toolName(st.Tool)
}

// schemaOf is the params schema of a tool, nil when unknown.
func (c *catalog) schemaOf(name string) *schema {
	return c.schemas[name]
}

// schema is the part of a tool's params schema (the subset of model.ValidateArgs) that a
// trace reads.
type schema struct {
	Type       string             `json:"type"`
	Properties map[string]*schema `json:"properties"`
	Items      *schema            `json:"items"`
	Enum       []json.RawMessage  `json:"enum"`
	Const      json.RawMessage    `json:"const"`
}

// argsShape is the content-free view of a call's arguments against the tool's schema s,
// which is nil when unknown (spec Section 5.2).
func argsShape(raw []byte, s *schema) ArgsShape {
	out := ArgsShape{Keys: map[string]string{}}
	members, ok := objectMembers(raw)
	if !ok {
		out.NotAnObject = true
		return out
	}
	for _, m := range members {
		var prop *schema
		defined := false
		if s != nil {
			prop, defined = s.Properties[m.key]
		}
		if !defined {
			out.UnknownKeys++
			continue
		}
		out.Keys[m.key] = valueClass(m.val, prop)
	}
	return out
}

type member struct {
	key string
	val json.RawMessage
}

// objectMembers decodes one JSON object and nothing after it, in member order.
func objectMembers(raw []byte) ([]member, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var out []member
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := kt.(string)
		if !ok {
			return nil, false
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		out = append(out, member{key, v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return out, true
}

// valueClass is the class of one argument value against its property schema s.
func valueClass(v json.RawMessage, s *schema) string {
	v = bytes.TrimSpace(v)
	if label, ok := enumLabel(v, s); ok {
		return "enum:" + label
	}
	if len(v) == 0 {
		return Other
	}
	switch v[0] {
	case '"':
		var str string
		if json.Unmarshal(v, &str) != nil {
			return Other
		}
		if kind, ok := handleKind(str); ok {
			return "handle:" + kind
		}
		return "string(" + strconv.Itoa(len(str)) + ")"
	case '{':
		return "object"
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(v, &items) != nil {
			return Other
		}
		return "array(" + strconv.Itoa(len(items)) + ")"
	case 't', 'f':
		return "bool"
	case 'n':
		return "null"
	}
	return "number"
}

var integerLiteral = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

// scalarOf decodes a string or an integer literal, the two forms of an enum member in
// model.ValidateArgs.
func scalarOf(raw []byte) (text string, isString, ok bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '"' {
		err := json.Unmarshal(raw, &text)
		return text, true, err == nil
	}
	if integerLiteral.Match(raw) {
		return string(raw), false, true
	}
	return "", false, false
}

// enumLabel is the schema's own value when s lists the allowed values (enum or const) and v
// is one of them.
func enumLabel(v []byte, s *schema) (string, bool) {
	if s == nil || (len(s.Enum) == 0 && s.Const == nil) {
		return "", false
	}
	text, isString, ok := scalarOf(v)
	if !ok {
		return "", false
	}
	allowed := s.Enum
	if s.Const != nil {
		allowed = append(allowed[:len(allowed):len(allowed)], s.Const)
	}
	for _, a := range allowed {
		if at, as, ok := scalarOf(a); ok && as == isString && at == text {
			return at, true
		}
	}
	return "", false
}

// handleFull matches a string that is exactly one handle, as turn.HandlePattern defines one.
var handleFull = regexp.MustCompile(`^(?:` + turn.HandlePattern() + `)$`)

// handleKinds are the kinds that turn.HandlePattern names, longest first. The pattern
// accepts any suffix after a kind, so the kind of a handle comes from this closed list and
// never from the handle's text. A test pins the list against the pattern.
var handleKinds = func() []string {
	kinds := []string{"NAME"}
	for _, k := range []string{"ZK_ADDR", "ADDR", "CONTACT", "TX", "URL", "AMT", "WALLET", "PERSON", "EMAIL", "PHONE", "STREET", "ACCOUNT", "ORDER"} {
		kinds = append(kinds, k, "EXT_"+k)
	}
	slices.SortStableFunc(kinds, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return kinds
}()

const myWalletHandle = "MY_WALLET"

// handleKind is the kind of s when s is exactly one handle: one of handleKinds, MY_WALLET,
// or Other for a handle that no listed kind names.
func handleKind(s string) (string, bool) {
	if !handleFull.MatchString(s) {
		return "", false
	}
	inner := strings.ToUpper(strings.TrimSpace(s[1 : len(s)-1]))
	if inner == myWalletHandle {
		return myWalletHandle, true
	}
	for _, k := range handleKinds {
		if strings.HasPrefix(inner, k+"_") {
			return k, true
		}
	}
	return Other, true
}

// resultView is the structural view of a stored tool result, nil for none. s is the tool's
// schema, which an invalid_arguments field is checked against.
func resultView(raw string, s *schema) *Result {
	if raw == "" {
		return nil
	}
	var r struct {
		Status string          `json:"status"`
		Code   string          `json:"code"`
		Retry  string          `json:"retry"`
		Data   json.RawMessage `json:"data"`
	}
	if json.Unmarshal([]byte(raw), &r) != nil {
		return &Result{Status: Other}
	}
	out := &Result{
		Status:    closedValue(r.Status, resultStatuses),
		Code:      token(r.Code),
		Retry:     closedValue(r.Retry, retryHints),
		DataBytes: len(r.Data),
	}
	if r.Code != turn.CodeInvalidArguments {
		return out
	}
	var detail struct {
		Field   string `json:"field"`
		Problem string `json:"problem"`
	}
	if json.Unmarshal(r.Data, &detail) != nil {
		return out
	}
	node, ok := fieldSchema(s, detail.Field)
	out.Field = Other
	if ok {
		out.Field = detail.Field
	}
	out.Problem = problemClass(detail.Problem, node, ok)
	return out
}

// fieldSchema walks the schema along an invalid_arguments field, such as items[0].to, and
// returns the schema of the field. ok is false when a segment is not a property name of the
// schema or an array index. The empty field is the arguments object.
func fieldSchema(root *schema, field string) (*schema, bool) {
	if field == "" {
		return root, true
	}
	node := root
	for _, seg := range strings.Split(field, ".") {
		name, rest, _ := strings.Cut(seg, "[")
		if node == nil || name == "" {
			return nil, false
		}
		child, ok := node.Properties[name]
		if !ok {
			return nil, false
		}
		node = child
		for rest != "" {
			index, after, ok := strings.Cut(rest, "]")
			if !ok || index == "" || strings.Trim(index, "0123456789") != "" || node == nil || node.Items == nil {
				return nil, false
			}
			node = node.Items
			if after == "" {
				break
			}
			if after[0] != '[' {
				return nil, false
			}
			rest = after[1:]
		}
	}
	return node, true
}

// argProblems are the fixed phrases of model.ValidateArgs (internal/model/schema.go). A test
// pins them against the phrases ValidateArgs writes.
var argProblems = set(
	"not a JSON object without repeated keys", "unknown property", "not an array", "more than maxItems",
	"fewer than minItems", "not a string", "longer than maxLength", "does not match pattern", "not an integer",
	"not a boolean", "not a string or integer", "does not equal const", "not in enum",
)

const missingRequired = "missing required property "

// problemClass is problem when it is a fixed phrase of model.ValidateArgs, "" for none, and
// Other for anything else. The one phrase that names a property passes only when the
// property is in the schema of the field.
func problemClass(problem string, node *schema, fieldOK bool) string {
	if problem == "" || argProblems[problem] {
		return problem
	}
	if quoted, ok := strings.CutPrefix(problem, missingRequired); ok && fieldOK && node != nil {
		if name, err := strconv.Unquote(quoted); err == nil {
			if _, ok := node.Properties[name]; ok {
				return problem
			}
		}
	}
	return Other
}
