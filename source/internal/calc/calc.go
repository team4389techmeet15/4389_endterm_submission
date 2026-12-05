// Package calc evaluates bounded symbolic arithmetic and conditional expressions
// over exact integer base units. It performs pure local computation with zero
// network, storage, or privacy dependencies.
package calc

import (
	"bytes"
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// MaxSteps bounds the number of steps in one calc_eval call.
	MaxSteps = 16
	// MaxSumItems bounds the number of operands in one sum step.
	MaxSumItems = 8
	// MaxCases bounds the number of conditional branches in one choose step.
	MaxCases = 8
	// MaxNodes bounds the expanded AST size of any step so description formatting
	// and DAG traversal stay strictly bounded.
	MaxNodes = 64
	// MaxDescLen caps the length of a Go-generated human expression description.
	MaxDescLen = 512
)

var (
	stepIDRe       = regexp.MustCompile(`^[a-z][a-z0-9_]{0,15}$`)
	factorRe       = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})(\.[0-9]{1,6})?$`)
	plainDecimalRe = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?$`)
	commaDecimalRe = regexp.MustCompile(`^[0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?$`)

	opPhrases = map[string]string{
		"gt":  "is more than",
		"gte": "is at least",
		"lt":  "is less than",
		"lte": "is at most",
		"eq":  "is exactly",
	}
)

// Error is a typed recoverable calculator error with a closed code and fixed message.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return "calc: " + e.Code + ": " + e.Message }

func fail(code, message string) error { return &Error{Code: code, Message: message} }

// Request is the decoded input of a calc_eval tool call.
type Request struct {
	Steps []Step `json:"steps"`
}

// Step is one typed symbolic computation step. Exactly one operation field must be set.
type Step struct {
	ID       string        `json:"id"`
	Scale    *ScaleStep    `json:"scale,omitempty"`
	Divide   *DivideStep   `json:"divide,omitempty"`
	Subtract *SubtractStep `json:"subtract,omitempty"`
	Sum      *SumStep      `json:"sum,omitempty"`
	Compare  *CompareStep  `json:"compare,omitempty"`
	Choose   *ChooseStep   `json:"choose,omitempty"`
}

type ScaleStep struct {
	Of string `json:"of"`
	By string `json:"by"`
}

type DivideStep struct {
	Of string `json:"of"`
	By string `json:"by"`
}

type SubtractStep struct {
	From  string `json:"from"`
	Minus string `json:"minus"`
}

type SumStep struct {
	Of []string `json:"of"`
}

type CompareStep struct {
	LHS string `json:"lhs"`
	Op  string `json:"op"`
	RHS string `json:"rhs"`
}

type ChooseCase struct {
	When string `json:"when"`
	Then string `json:"then"`
}

type ChooseStep struct {
	Cases []ChooseCase `json:"cases"`
	Else  string       `json:"else"`
	Asset string       `json:"asset,omitempty"`
}

// Operand is a resolved input value supplied by the caller for an external handle
// or typed decimal literal.
type Operand struct {
	// Asset and Decimals identify the token unit when known. When Asset is empty,
	// Digits holds an untyped decimal that adopts the step's asset.
	Asset    string
	Decimals uint8
	Base     *big.Int
	Digits   string
	// Handle is the vault handle (if any) recorded in lineage Inputs.
	Handle string
	// Label optionally overrides the human description of this leaf (for example
	// "balance 81.5 USDC"). When empty, FormatBase(Base, Decimals) + " " + Asset is used.
	Label string
	// Sensitive marks values derived from hidden chain balances or prior sensitive
	// calculations that consume probe budget when compared.
	Sensitive bool
	// CheckAsset, when non-nil, validates the resolved step asset for this operand
	// before an untyped operand adopts it (for example enforcing typed fiat or
	// prior-turn asset constraints).
	CheckAsset func(asset string) error
}

// Hooks supplies external operand resolution, asset decimal lookup, and probe-budget
// enforcement to Evaluate.
type Hooks struct {
	// Resolve resolves a non-step-ID operand string (such as "[AMT_1]" or "50").
	Resolve func(raw string) (Operand, error)
	// Decimals returns the decimal precision for an asset symbol.
	Decimals func(asset string) (uint8, bool)
	// ChargeCompare is called whenever a compare step inspects a sensitive operand.
	// Returning an error aborts evaluation immediately.
	ChargeCompare func(stepID string, inputs []string) error
}

// ResultKind names the output kind of one evaluated step.
type ResultKind uint8

const (
	KindAmount ResultKind = iota + 1
	KindBool
	KindRatio
	KindNone
)

// StepResult is the typed output of one evaluated step.
type StepResult struct {
	ID        string
	Kind      ResultKind
	Amount    *big.Int
	Asset     string
	Decimals  uint8
	Bool      bool
	Expr      string
	Inputs    []string
	Sensitive bool
}

// DecodeRequest strictly decodes JSON into a Request, rejecting unknown fields.
func DecodeRequest(raw []byte) (Request, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var req Request
	if err := dec.Decode(&req); err != nil {
		return Request{}, fail("args_invalid", "Fill in exactly the fields of the tool.")
	}
	var trailing any
	if dec.Decode(&trailing) == nil {
		return Request{}, fail("args_invalid", "Fill in exactly the fields of the tool.")
	}
	return req, nil
}

// IsStepID reports whether s matches the valid step identifier grammar.
func IsStepID(s string) bool { return stepIDRe.MatchString(s) }

// Evaluate validates and evaluates req in exact integer base units with memoized
// O(N) DAG execution and constant-shape zero handling for underflow and zero division.
func Evaluate(req Request, hooks Hooks) ([]StepResult, error) {
	if len(req.Steps) == 0 || len(req.Steps) > MaxSteps {
		return nil, fail("args_invalid", "Give one to sixteen steps.")
	}
	if hooks.Resolve == nil || hooks.Decimals == nil {
		return nil, fail("internal", "Calculator hooks are not configured.")
	}

	nodes := make(map[string]*node, len(req.Steps))
	memo := make(map[*node]value, len(req.Steps))
	out := make([]StepResult, 0, len(req.Steps))

	for _, st := range req.Steps {
		if _, dup := nodes[st.ID]; dup || !stepIDRe.MatchString(st.ID) {
			return nil, fail("args_invalid", "Each step needs a unique lowercase identifier.")
		}
		n, err := buildStep(st, nodes, hooks)
		if err != nil {
			return nil, err
		}
		if !n.fits(MaxNodes) {
			return nil, fail("plan_too_large", "The expression is too large. Reuse earlier steps fewer times.")
		}
		inputs := n.inputs()
		if n.kind == "compare" && n.sensitive && hooks.ChargeCompare != nil {
			if err := hooks.ChargeCompare(st.ID, inputs); err != nil {
				return nil, err
			}
		}
		v := n.eval(memo)
		nodes[st.ID] = n

		sr := StepResult{
			ID:        st.ID,
			Asset:     n.asset,
			Decimals:  n.decimals,
			Expr:      truncateDesc(n.describe(), MaxDescLen),
			Inputs:    inputs,
			Sensitive: n.sensitive,
		}
		switch {
		case n.kind == "compare":
			sr.Kind = KindBool
			sr.Bool = v.truth
		case n.kind == "ratio":
			sr.Kind = KindRatio
		case v.none:
			sr.Kind = KindNone
		default:
			sr.Kind = KindAmount
			sr.Amount = new(big.Int).Set(v.amount)
		}
		out = append(out, sr)
	}
	return out, nil
}

type node struct {
	kind       string // fixed, scale, divide, ratio, subtract, sum, compare, choose
	asset      string
	decimals   uint8
	base       *big.Int
	digits     string
	handle     string
	label      string
	sensitive  bool
	checkAsset func(asset string) error
	factor     string
	op         string
	args       []*node
	cases      []branch
	elseNode   *node
}

type branch struct {
	when, then *node
}

type value struct {
	amount   *big.Int
	truth    bool
	num, den *big.Int
	none     bool
}

func (n *node) isBool() bool   { return n.kind == "compare" }
func (n *node) isRatio() bool  { return n.kind == "ratio" }
func (n *node) isAmount() bool { return !n.isBool() && !n.isRatio() }

func (n *node) eval(memo map[*node]value) value {
	if cached, ok := memo[n]; ok {
		return cached
	}
	arg := func(i int) *big.Int {
		v := n.args[i].eval(memo)
		if v.none || v.amount == nil {
			// Constant-shape zero: a none operand never leaks branch info via error.
			return new(big.Int)
		}
		return v.amount
	}
	var res value
	switch n.kind {
	case "fixed":
		if n.base == nil {
			res = value{amount: new(big.Int)}
		} else {
			res = value{amount: new(big.Int).Set(n.base)}
		}
	case "scale":
		x := arg(0)
		num, den := decimalFraction(n.factor)
		if len(n.args) == 2 {
			r := n.args[1].eval(memo)
			num, den = r.num, r.den
		}
		v := new(big.Int).Mul(x, num)
		res = value{amount: v.Quo(v, den)}
	case "divide":
		x := arg(0)
		num, den := decimalFraction(n.factor)
		v := new(big.Int).Mul(x, den)
		res = value{amount: v.Quo(v, num)}
	case "ratio":
		a := arg(0)
		b := arg(1)
		if b.Sign() == 0 {
			// Constant-shape 0/1 ratio prevents divide-by-zero side-channel leaks.
			res = value{num: new(big.Int), den: big.NewInt(1)}
		} else {
			res = value{num: new(big.Int).Set(a), den: new(big.Int).Set(b)}
		}
	case "subtract":
		a := arg(0)
		b := arg(1)
		v := new(big.Int).Sub(a, b)
		if v.Sign() < 0 {
			// Constant-shape zero clamp prevents underflow side-channel leaks.
			v.SetInt64(0)
		}
		res = value{amount: v}
	case "sum":
		v := new(big.Int)
		for i := range n.args {
			v.Add(v, arg(i))
		}
		res = value{amount: v}
	case "compare":
		a := arg(0)
		b := arg(1)
		res = value{truth: holds(a.Cmp(b), n.op)}
	case "choose":
		matched := false
		for _, c := range n.cases {
			if c.when.eval(memo).truth {
				res = c.then.eval(memo)
				matched = true
				break
			}
		}
		if !matched {
			if n.elseNode == nil {
				res = value{none: true}
			} else {
				res = n.elseNode.eval(memo)
			}
		}
	}
	memo[n] = res
	return res
}

func (n *node) fits(limit int) bool {
	count := 0
	var walk func(*node) bool
	walk = func(m *node) bool {
		if m == nil {
			return true
		}
		count++
		if count > limit {
			return false
		}
		for _, a := range m.args {
			if !walk(a) {
				return false
			}
		}
		for _, c := range m.cases {
			if !walk(c.when) || !walk(c.then) {
				return false
			}
		}
		return walk(m.elseNode)
	}
	return walk(n)
}

func (n *node) inputs() []string {
	var out []string
	seen := make(map[*node]bool)
	var walk func(*node)
	walk = func(m *node) {
		if m == nil || seen[m] {
			return
		}
		seen[m] = true
		if m.handle != "" && !slices.Contains(out, m.handle) {
			out = append(out, m.handle)
		}
		for _, a := range m.args {
			walk(a)
		}
		for _, c := range m.cases {
			walk(c.when)
			walk(c.then)
		}
		walk(m.elseNode)
	}
	walk(n)
	return out
}

func (n *node) describe() string {
	inner := func(m *node) string {
		if m.kind == "subtract" || m.kind == "sum" || m.kind == "divide" || m.kind == "ratio" {
			return "(" + m.describe() + ")"
		}
		return m.describe()
	}
	switch n.kind {
	case "fixed":
		if n.label != "" {
			return n.label
		}
		return FormatBase(n.base, n.decimals) + " " + n.asset
	case "scale":
		if len(n.args) == 2 {
			return inner(n.args[0]) + " × (" + n.args[1].describe() + ")"
		}
		return n.factor + " × " + inner(n.args[0])
	case "divide":
		return inner(n.args[0]) + " ÷ " + n.factor
	case "ratio":
		return inner(n.args[0]) + " ÷ " + inner(n.args[1])
	case "subtract":
		return inner(n.args[0]) + " minus " + inner(n.args[1])
	case "sum":
		parts := make([]string, len(n.args))
		for i, a := range n.args {
			parts[i] = inner(a)
		}
		return strings.Join(parts, " plus ")
	case "compare":
		return n.args[0].describe() + " " + opPhrases[n.op] + " " + n.args[1].describe()
	case "choose":
		parts := make([]string, 0, len(n.cases)+1)
		for i, c := range n.cases {
			lead := "if"
			if i > 0 {
				lead = "otherwise if"
			}
			parts = append(parts, lead+" "+c.when.describe()+", "+c.then.describe())
		}
		if n.elseNode == nil {
			parts = append(parts, "otherwise nothing")
		} else {
			parts = append(parts, "otherwise "+n.elseNode.describe())
		}
		return strings.Join(parts, "; ")
	}
	return n.kind
}

func buildStep(st Step, nodes map[string]*node, hooks Hooks) (*node, error) {
	kinds := 0
	for _, set := range []bool{
		st.Scale != nil,
		st.Divide != nil,
		st.Subtract != nil,
		st.Sum != nil,
		st.Compare != nil,
		st.Choose != nil,
	} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		return nil, fail("args_invalid", "Each step has exactly one of scale, divide, subtract, sum, compare or choose.")
	}

	switch {
	case st.Scale != nil:
		x, err := resolveAmounts(nodes, hooks, "", st.Scale.Of)
		if err != nil {
			return nil, err
		}
		n := &node{kind: "scale", args: x, asset: x[0].asset, decimals: x[0].decimals, sensitive: x[0].sensitive}
		if r, ok := nodes[st.Scale.By]; ok {
			if !r.isRatio() {
				return nil, fail("args_invalid", "Scale by a positive decimal or by an earlier divide ratio step.")
			}
			n.args = append(n.args, r)
			n.sensitive = n.sensitive || r.sensitive
			return n, nil
		}
		f, err := checkFactor(st.Scale.By)
		if err != nil {
			return nil, err
		}
		n.factor = f
		return n, nil

	case st.Divide != nil:
		// If By is a positive decimal constant (and not a step ID), divide amount by scalar.
		if _, isStep := nodes[st.Divide.By]; !isStep && factorRe.MatchString(st.Divide.By) {
			x, err := resolveAmounts(nodes, hooks, "", st.Divide.Of)
			if err != nil {
				return nil, err
			}
			f, err := checkFactor(st.Divide.By)
			if err != nil {
				return nil, err
			}
			return &node{kind: "divide", factor: f, args: x, asset: x[0].asset, decimals: x[0].decimals, sensitive: x[0].sensitive}, nil
		}
		x, err := resolveAmounts(nodes, hooks, "", st.Divide.Of, st.Divide.By)
		if err != nil {
			return nil, err
		}
		return &node{kind: "ratio", args: x, sensitive: x[0].sensitive || x[1].sensitive}, nil

	case st.Subtract != nil:
		x, err := resolveAmounts(nodes, hooks, "", st.Subtract.From, st.Subtract.Minus)
		if err != nil {
			return nil, err
		}
		return &node{kind: "subtract", args: x, asset: x[0].asset, decimals: x[0].decimals, sensitive: x[0].sensitive || x[1].sensitive}, nil

	case st.Sum != nil:
		if len(st.Sum.Of) < 2 || len(st.Sum.Of) > MaxSumItems {
			return nil, fail("args_invalid", "Add two to eight amounts.")
		}
		x, err := resolveAmounts(nodes, hooks, "", st.Sum.Of...)
		if err != nil {
			return nil, err
		}
		sens := false
		for _, item := range x {
			sens = sens || item.sensitive
		}
		return &node{kind: "sum", args: x, asset: x[0].asset, decimals: x[0].decimals, sensitive: sens}, nil

	case st.Compare != nil:
		if _, ok := opPhrases[st.Compare.Op]; !ok {
			return nil, fail("args_invalid", "op must be one of gt, gte, lt, lte, eq.")
		}
		x, err := resolveAmounts(nodes, hooks, "", st.Compare.LHS, st.Compare.RHS)
		if err != nil {
			return nil, err
		}
		return &node{kind: "compare", op: st.Compare.Op, args: x, sensitive: x[0].sensitive || x[1].sensitive}, nil

	default:
		return buildChoose(st.Choose, nodes, hooks)
	}
}

func buildChoose(c *ChooseStep, nodes map[string]*node, hooks Hooks) (*node, error) {
	if len(c.Cases) == 0 || len(c.Cases) > MaxCases {
		return nil, fail("args_invalid", "Give one to eight cases.")
	}
	n := &node{kind: "choose"}
	rawAmounts := make([]string, 0, len(c.Cases)+1)
	sens := false
	for _, cs := range c.Cases {
		when, ok := nodes[cs.When]
		if !ok || !when.isBool() {
			return nil, fail("args_invalid", "Each case's when must name an earlier compare step.")
		}
		sens = sens || when.sensitive
		n.cases = append(n.cases, branch{when: when})
		rawAmounts = append(rawAmounts, cs.Then)
	}
	hasElse := c.Else != "" && c.Else != "none"
	if hasElse {
		rawAmounts = append(rawAmounts, c.Else)
	}
	fitted, err := resolveAmounts(nodes, hooks, strings.ToUpper(strings.TrimSpace(c.Asset)), rawAmounts...)
	if err != nil {
		return nil, err
	}
	for i := range n.cases {
		n.cases[i].then = fitted[i]
		sens = sens || fitted[i].sensitive
	}
	if hasElse {
		n.elseNode = fitted[len(fitted)-1]
		sens = sens || n.elseNode.sensitive
	}
	n.asset = fitted[0].asset
	n.decimals = fitted[0].decimals
	n.sensitive = sens
	return n, nil
}

func resolveOperand(raw string, nodes map[string]*node, hooks Hooks) (*node, error) {
	if existing, ok := nodes[raw]; ok {
		return existing, nil
	}
	if stepIDRe.MatchString(raw) {
		return nil, fail("step_unknown", "Name a step that comes earlier in the calculation.")
	}
	op, err := hooks.Resolve(raw)
	if err != nil {
		return nil, err
	}
	var base *big.Int
	if op.Base != nil {
		base = new(big.Int).Set(op.Base)
	}
	return &node{
		kind:       "fixed",
		asset:      strings.ToUpper(strings.TrimSpace(op.Asset)),
		decimals:   op.Decimals,
		base:       base,
		digits:     op.Digits,
		handle:     op.Handle,
		label:      op.Label,
		sensitive:  op.Sensitive,
		checkAsset: op.CheckAsset,
	}, nil
}

func resolveAmounts(nodes map[string]*node, hooks Hooks, explicitAsset string, raws ...string) ([]*node, error) {
	resolved := make([]*node, len(raws))
	for i, raw := range raws {
		n, err := resolveOperand(raw, nodes, hooks)
		if err != nil {
			return nil, err
		}
		if !n.isAmount() {
			return nil, fail("args_invalid", "A compare step is true or false and a ratio is not an amount; use an amount.")
		}
		resolved[i] = n
	}

	asset := explicitAsset
	var decimals uint8
	if asset != "" {
		d, ok := hooks.Decimals(asset)
		if !ok {
			return nil, fail("asset_unknown", "Use a supported asset symbol on the active network.")
		}
		decimals = d
	}
	for _, n := range resolved {
		if n.asset == "" {
			continue
		}
		if asset != "" && n.asset != asset {
			if n.checkAsset != nil {
				if err := n.checkAsset(asset); err != nil {
					return nil, err
				}
			}
			return nil, fail("asset_mismatch", "All amounts in a step must share the same asset.")
		}
		asset = n.asset
		decimals = n.decimals
	}
	if asset == "" {
		return nil, fail("asset_unknown", "Include at least one amount with an asset, or specify asset.")
	}
	if decimals == 0 {
		if d, ok := hooks.Decimals(asset); ok {
			decimals = d
		}
	}

	out := make([]*node, len(resolved))
	for i, n := range resolved {
		if n.checkAsset != nil {
			if err := n.checkAsset(asset); err != nil {
				return nil, err
			}
		}
		if n.asset != "" {
			out[i] = n
			continue
		}
		base, ok := ParseBaseUnits(n.digits, decimals)
		if !ok {
			return nil, fail("amount_format", "Use a positive decimal within the asset's decimal precision.")
		}
		out[i] = &node{
			kind:      "fixed",
			asset:     asset,
			decimals:  decimals,
			base:      base,
			handle:    n.handle,
			label:     n.label,
			sensitive: n.sensitive,
		}
	}
	return out, nil
}

func checkFactor(v string) (string, error) {
	if !factorRe.MatchString(v) {
		return "", fail("factor_invalid", "Use a positive decimal factor.")
	}
	num, _ := decimalFraction(v)
	if num.Sign() <= 0 {
		return "", fail("factor_invalid", "Use a positive decimal factor.")
	}
	return v, nil
}

func holds(cmp int, op string) bool {
	switch op {
	case "gt":
		return cmp > 0
	case "gte":
		return cmp >= 0
	case "lt":
		return cmp < 0
	case "lte":
		return cmp <= 0
	case "eq":
		return cmp == 0
	}
	return false
}

func decimalFraction(r string) (num, den *big.Int) {
	whole, frac, _ := strings.Cut(r, ".")
	num, _ = new(big.Int).SetString(whole+frac, 10)
	return num, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(frac))), nil)
}

// ParseBaseUnits converts a plain or comma-grouped non-negative decimal string into
// integer base units of an asset with the given decimal precision.
func ParseBaseUnits(raw string, decimals uint8) (*big.Int, bool) {
	s := strings.TrimSpace(raw)
	if commaDecimalRe.MatchString(s) {
		s = strings.ReplaceAll(s, ",", "")
	}
	if !plainDecimalRe.MatchString(s) {
		return nil, false
	}
	whole, frac, _ := strings.Cut(s, ".")
	frac = strings.TrimRight(frac, "0")
	if len(frac) > int(decimals) {
		return nil, false
	}
	padded := whole + frac + strings.Repeat("0", int(decimals)-len(frac))
	base, ok := new(big.Int).SetString(padded, 10)
	if !ok || base.Sign() < 0 {
		return nil, false
	}
	return base, true
}

// FormatBase formats non-negative integer base units as a trimmed decimal string.
func FormatBase(base *big.Int, decimals uint8) string {
	if base == nil {
		return "0"
	}
	digits := base.String()
	if decimals == 0 {
		return digits
	}
	if len(digits) <= int(decimals) {
		digits = strings.Repeat("0", int(decimals)-len(digits)+1) + digits
	}
	whole := digits[:len(digits)-int(decimals)]
	frac := strings.TrimRight(digits[len(digits)-int(decimals):], "0")
	if frac == "" {
		return whole
	}
	return whole + "." + frac
}

func truncateDesc(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		cut := max
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := max - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
