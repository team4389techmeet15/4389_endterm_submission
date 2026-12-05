package capflow

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
)

// Extractor is the quarantined model. It answers query in the JSON schema of class c and
// returns the decoded object, including HaveEnoughInfoField. It has no tools.
type Extractor interface {
	Extract(ctx context.Context, query string, c *Class) (map[string]any, error)
}

// Config configures an interpreter.
type Config struct {
	Tools []*Tool
	// QLLM is the quarantined model behind query_ai_assistant. nil disables the builtin.
	QLLM Extractor
	// QLLMReader is the principal of the quarantined model. Data the program sends to it
	// must be readable by this principal. Default "qllm".
	QLLMReader string
	Confirmer  Confirmer
	// Request is the user's request, passed to policies.
	Request string
	// MaxSteps bounds evaluation steps across the interpreter's life. Default 1,000,000.
	MaxSteps int
	// NonStrict turns off control-flow dependencies (the paper's non-strict mode). Off by
	// default; it weakens the guarantees and exists only for comparison.
	NonStrict bool
	// Classes are host classes the program may name, such as tool result types. A
	// program may not redefine them.
	Classes []*Class
	// ReaderMaxBytes bounds the text of one quarantined-model request. Data passed with
	// data= is read in parts that fit; zero sends it in one request. Set it for a small
	// local reader with a short context window.
	ReaderMaxBytes int
	// ReaderMaxFields bounds the fields of one reader class, so a small reader answers
	// a schema it can fill. Zero keeps the general limit.
	ReaderMaxFields int
}

// Output is one print() call.
type Output struct {
	Text string
	Caps Caps
}

// CallRecord is one attempted tool call.
type CallRecord struct {
	Tool      string
	Decision  Decision
	Confirmed bool
	Ran       bool
	Err       string
}

// Interp runs programs. Globals persist across Exec calls, so a program that failed can
// be continued by a new program without repeating calls that already ran.
type Interp struct {
	cfg     Config
	tools   map[string]*Tool
	globals map[string]Value
	// nameCaps holds, for each name, the control context of every place that wrote or
	// could have written it. Whether the name exists depends on these caps.
	nameCaps map[string]Caps
	host     map[string]bool // host class names
	scopes   []map[string]Value
	ctl      Caps // control context; every source in it is marked Control
	// baseCtl is the control context a new program starts in. A repair program exists
	// only because an earlier program failed, so it depends on what that failure
	// depended on.
	baseCtl Caps
	// raised holds the caps of every operation that ran and could have failed because of
	// data. A failure stops the program, so every later statement runs only because
	// these operations did not fail: raised is part of the control context from the point
	// it is added until the interpreter is discarded.
	raised Caps
	// exitCaps collects, for the innermost loop, the control context of every break or
	// continue that ran and of every condition that could choose one.
	exitCaps *Caps
	steps    int
	ctx      context.Context
	outputs  []Output
	written  map[cacheKey]map[string]bool
	// trustedStrings holds every string a trusted tool returned whose bytes came only
	// from trusted tools, so a policy can check an address by value.
	trustedStrings map[string]bool
	outBytes       int
	calls          []CallRecord
	builtins       map[string]Value
}

// NewInterp returns an interpreter for cfg.
func NewInterp(cfg Config) (*Interp, error) {
	if cfg.QLLMReader == "" {
		cfg.QLLMReader = "qllm"
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 1_000_000
	}
	in := &Interp{cfg: cfg, tools: map[string]*Tool{}, globals: map[string]Value{},
		nameCaps: map[string]Caps{}, host: map[string]bool{},
		written: map[cacheKey]map[string]bool{}, trustedStrings: map[string]bool{}}
	in.builtins = in.makeBuiltins()
	for _, t := range cfg.Tools {
		if t == nil || t.Name == "" || t.Run == nil {
			return nil, fmt.Errorf("capflow: tool needs a name and Run")
		}
		if _, dup := in.tools[t.Name]; dup {
			return nil, fmt.Errorf("capflow: tool %s declared twice", t.Name)
		}
		if _, clash := in.builtins[t.Name]; clash {
			return nil, fmt.Errorf("capflow: tool %s shadows a builtin", t.Name)
		}
		in.tools[t.Name] = t
	}
	for _, c := range cfg.Classes {
		in.globals[c.Name] = Value{kind: KindClass, cls: c, caps: CodeCaps}
		in.host[c.Name] = true
	}
	return in, nil
}

// Outputs returns everything printed so far.
func (in *Interp) Outputs() []Output { return append([]Output(nil), in.outputs...) }

// Calls returns every tool call attempted so far.
func (in *Interp) Calls() []CallRecord { return append([]CallRecord(nil), in.calls...) }

// Global returns a global variable.
func (in *Interp) Global(name string) (Value, bool) {
	v, ok := in.globals[name]
	return v, ok
}

// GlobalNames lists every defined variable and class, sorted.
func (in *Interp) GlobalNames() []string {
	out := make([]string, 0, len(in.globals))
	for k := range in.globals {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// VisibleNames lists the defined names whose existence depends only on data that
// principal may read and that is trusted. Only these names may be shown to the planner:
// the existence of a name written in a branch tells which branch ran.
func (in *Interp) VisibleNames(principal string) []string {
	var out []string
	for _, k := range in.GlobalNames() {
		c := in.nameCaps[k]
		if c.Trusted() && c.CanRead(principal) {
			out = append(out, k)
		}
	}
	return out
}

// AddBaseControl makes every later program depend on c.
func (in *Interp) AddBaseControl(c Caps) { in.baseCtl = in.baseCtl.Union(c.AsControl()) }

type flow int

const (
	flowNormal flow = iota
	flowBreak
	flowContinue
)

// errBudget is panicked by bounded walks over values (repr, deep caps, equality) and
// recovered in Exec as a LimitError.
var errBudget = errors.New("walk budget exhausted")

// Exec parses and runs src. A returned *Error carries the line and the caps of the data it
// depends on. A panic inside the interpreter becomes a RuntimeError; it never crashes
// the host.
func (in *Interp) Exec(ctx context.Context, src string) (err error) {
	prog, perr := Parse(src)
	if perr != nil {
		return perr
	}
	in.ctx = ctx
	in.ctl = in.baseCtl.Union(in.raised)
	in.scopes = nil
	in.exitCaps = nil
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok && errors.Is(e, errBudget) {
				err = &Error{Type: "LimitError", Msg: "a value is too large to process", Caps: in.ctl}
				return
			}
			err = &Error{Type: "RuntimeError", Msg: "internal interpreter error", Caps: in.ctl.Union(taintAll)}
		}
	}()
	_, err = in.execBlock(prog)
	if err != nil {
		var pe *Error
		if errors.As(err, &pe) {
			return pe
		}
		return &Error{Type: "RuntimeError", Msg: err.Error(), Caps: in.ctl}
	}
	return nil
}

// taintAll marks an error whose cause is unknown as untrusted, so its details never
// reach the planner.
var taintAll = NewCaps([]Source{{Kind: SourceTool, Name: "unknown"}}, []string{})

func (in *Interp) step() error {
	in.steps++
	if in.steps > in.cfg.MaxSteps {
		return &Error{Type: "LimitError", Msg: "the program ran too many steps"}
	}
	if in.steps%1024 == 0 && in.ctx != nil {
		if err := in.ctx.Err(); err != nil {
			return &Error{Type: "LimitError", Msg: "the program was stopped: " + err.Error()}
		}
	}
	return nil
}

func (in *Interp) strict() bool { return !in.cfg.NonStrict }

// withControl runs f with c added to the control context.
func (in *Interp) withControl(c Caps, f func() (flow, error)) (flow, error) {
	if !in.strict() {
		return f()
	}
	saved := in.ctl
	in.ctl = in.ctl.Union(c.AsControl())
	defer func() { in.ctl = saved.Union(in.raised) }()
	return f()
}

// mayRaise records that an operation whose success depends on c ran. Whether the program
// continues past it depends on c and on the control context that reached it.
func (in *Interp) mayRaise(c Caps) {
	if !in.strict() || (c.Trusted() && c.Public()) {
		return
	}
	rc := c.Union(in.ctl).AsControl()
	in.raised = in.raised.Union(rc)
	in.ctl = in.ctl.Union(rc)
}

// withControlV is withControl for expressions.
func (in *Interp) withControlV(c Caps, f func() (Value, error)) (Value, error) {
	var v Value
	_, err := in.withControl(c, func() (flow, error) {
		var err error
		v, err = f()
		return flowNormal, err
	})
	return v, err
}

// addControl adds c to the control context until the enclosing withControl returns.
func (in *Interp) addControl(c Caps) {
	if in.strict() {
		in.ctl = in.ctl.Union(c.AsControl())
	}
}

func (in *Interp) execBlock(body []stmt) (flow, error) {
	for _, s := range body {
		fl, err := in.exec(s)
		if err != nil {
			return flowNormal, in.annotate(err, s.line())
		}
		if fl != flowNormal {
			return fl, nil
		}
	}
	return flowNormal, nil
}

// annotate sets the line of an error and adds the control context to its caps: whether
// an error happens depends on every condition that led to it.
func (in *Interp) annotate(err error, line int) error {
	var pe *Error
	if !errors.As(err, &pe) {
		pe = &Error{Type: "RuntimeError", Msg: err.Error()}
	}
	if pe.Line == 0 {
		pe.Line = line
	}
	pe.Caps = pe.Caps.Union(in.ctl)
	return pe
}

func (in *Interp) exec(s stmt) (flow, error) {
	if err := in.step(); err != nil {
		return flowNormal, err
	}
	switch s := s.(type) {
	case *passStmt, *importStmt:
		return flowNormal, nil
	case *exprStmt:
		_, err := in.eval(s.x)
		return flowNormal, err
	case *assignStmt:
		v, err := in.eval(s.val)
		if err != nil {
			return flowNormal, err
		}
		for _, t := range s.targets {
			if err := in.assign(t, v); err != nil {
				return flowNormal, err
			}
		}
		return flowNormal, nil
	case *augAssignStmt:
		target := s.target
		var cur Value
		var err error
		if ix, ok := s.target.(*indexExpr); ok {
			// Evaluate the container and the index once, as Python does, so a call in
			// them is not repeated.
			cont, err := in.eval(ix.x)
			if err != nil {
				return flowNormal, err
			}
			if _, isSlice := ix.index.(*sliceExpr); isSlice {
				return flowNormal, errorf("SyntaxError", Caps{}, "augmented assignment to a slice is not supported")
			}
			idx, err := in.eval(ix.index)
			if err != nil {
				return flowNormal, err
			}
			in.mayRaise(cont.Caps().Union(in.deep(idx)))
			if cur, err = in.index(cont, idx); err != nil {
				return flowNormal, err
			}
			target = &indexExpr{ix.pos, &constExpr{ix.pos, cont}, &constExpr{ix.pos, idx}}
		} else if cur, err = in.eval(s.target); err != nil {
			return flowNormal, err
		}
		r, err := in.eval(s.val)
		if err != nil {
			return flowNormal, err
		}
		in.mayRaise(cur.Caps().Union(in.deep(r)))
		if s.op == "+" && cur.kind == KindList {
			// list += iterable extends in place, as in Python.
			items, err := in.iterate(r)
			if err != nil {
				return flowNormal, err
			}
			if err := in.checkSize(len(cur.list.items) + len(items)); err != nil {
				return flowNormal, err
			}
			for _, it := range items {
				if err := in.checkNoCycle(cur, it); err != nil {
					return flowNormal, err
				}
			}
			cur.list.items = append(cur.list.items, items...)
			cur.list.caps = cur.list.caps.Union(r.Caps()).Union(cur.caps).Union(in.ctl)
			in.heapTaint(cur.caps)
			return flowNormal, nil
		}
		nv, err := in.binop(s.op, cur, r)
		if err != nil {
			return flowNormal, err
		}
		return flowNormal, in.assign(target, nv)
	case *ifStmt:
		tv, err := in.eval(s.test)
		if err != nil {
			return flowNormal, err
		}
		tc := tv.Caps()
		branch := s.orelse
		if tv.Truthy() {
			branch = s.body
		}
		fl, err := in.withControl(tc, func() (flow, error) { return in.execBlock(branch) })
		if err != nil {
			return fl, err
		}
		// Implicit flow: what either branch could write now depends on the test, also
		// when the branch that ran left it unchanged.
		in.taintWritten(tc, cacheKey{siteIf, s}, s.body, s.orelse)
		// In a run where the other branch is taken, something in it may fail and stop
		// the program, so getting past this if depends on the test.
		if stmtsMayFail(s.body) || stmtsMayFail(s.orelse) {
			in.mayRaise(tc)
		}
		if in.exitCaps != nil && (containsLoopExit(s.body) || containsLoopExit(s.orelse)) {
			// The rest of this iteration runs only if no exit was chosen here.
			*in.exitCaps = in.exitCaps.Union(tc.AsControl()).Union(in.ctl)
			in.addControl(*in.exitCaps)
		}
		return fl, nil
	case *forStmt:
		return in.execFor(s)
	case *whileStmt:
		return in.execWhile(s)
	case *breakStmt, *continueStmt:
		if in.exitCaps == nil {
			return flowNormal, errorf("SyntaxError", Caps{}, "'break' or 'continue' outside loop")
		}
		*in.exitCaps = in.exitCaps.Union(in.ctl)
		if _, ok := s.(*breakStmt); ok {
			return flowBreak, nil
		}
		return flowContinue, nil
	case *classStmt:
		if in.host[s.name] {
			return flowNormal, errorf("NameError", Caps{}, "class %s is defined by the host and cannot be redefined", s.name)
		}
		c, err := in.defineClass(s)
		if err != nil {
			return flowNormal, err
		}
		in.globals[c.Name] = Value{kind: KindClass, cls: c, caps: CodeCaps.Union(in.ctl)}
		in.nameCaps[c.Name] = in.nameCaps[c.Name].Union(in.ctl)
		return flowNormal, nil
	}
	return flowNormal, &Error{Type: "SyntaxError", Msg: "unsupported statement"}
}

// loopEnd finishes a loop: implicit flows from the loop's control caps, and, when the
// loop's else clause can leave an enclosing loop, the dependency of that enclosing loop
// on whether this loop broke.
func (in *Interp) loopEnd(node stmt, loopCaps Caps, body, orelse []stmt, target expr, outer *Caps) {
	in.taintWritten(loopCaps, cacheKey{siteLoop, node}, body, orelse)
	// The number of iterations depends on loopCaps; any of them may fail.
	if stmtsMayFail(body) || stmtsMayFail(orelse) {
		in.mayRaise(loopCaps)
	}
	if target != nil {
		in.taintWritten(loopCaps, cacheKey{siteLoopTarget, node}, []stmt{&assignStmt{targets: []expr{target}}})
	}
	if outer != nil && containsLoopExit(orelse) {
		*outer = outer.Union(loopCaps.AsControl()).Union(in.ctl)
		in.addControl(*outer)
	}
}

func (in *Interp) execFor(s *forStmt) (flow, error) {
	iv, err := in.eval(s.iter)
	if err != nil {
		return flowNormal, err
	}
	in.mayRaise(iv.Caps())
	items, err := in.iterate(iv)
	if err != nil {
		return flowNormal, err
	}
	// The number of iterations, and so which element each binding holds, depend on the
	// iterable's structure.
	loopCaps := iv.Caps()
	outer := in.exitCaps
	var exits Caps
	broke := false
	_, err = in.withControl(loopCaps, func() (flow, error) {
		in.exitCaps = &exits
		defer func() { in.exitCaps = outer }()
		for _, it := range items {
			if err := in.step(); err != nil {
				return flowNormal, err
			}
			if err := in.assign(s.target, it.WithCaps(loopCaps.AsControl())); err != nil {
				return flowNormal, err
			}
			fl, err := in.execBlock(s.body)
			if err != nil {
				return flowNormal, err
			}
			// Later iterations run only because no break happened.
			in.addControl(exits)
			loopCaps = loopCaps.Union(exits.AsControl())
			if fl == flowBreak {
				broke = true
				break
			}
		}
		return flowNormal, nil
	})
	if err != nil {
		return flowNormal, err
	}
	var fl flow
	if !broke && len(s.orelse) > 0 {
		fl, err = in.withControl(loopCaps, func() (flow, error) { return in.execBlock(s.orelse) })
		if err != nil {
			return flowNormal, err
		}
	}
	in.loopEnd(s, loopCaps, s.body, s.orelse, s.target, outer)
	return fl, nil
}

func (in *Interp) execWhile(s *whileStmt) (flow, error) {
	var loopCaps Caps
	outer := in.exitCaps
	var exits Caps
	broke := false
	_, err := in.withControl(Caps{}, func() (flow, error) {
		in.exitCaps = &exits
		defer func() { in.exitCaps = outer }()
		for {
			if err := in.step(); err != nil {
				return flowNormal, err
			}
			tv, err := in.eval(s.test)
			if err != nil {
				return flowNormal, err
			}
			loopCaps = loopCaps.Union(tv.Caps())
			in.addControl(tv.Caps())
			if !tv.Truthy() {
				return flowNormal, nil
			}
			fl, err := in.execBlock(s.body)
			if err != nil {
				return flowNormal, err
			}
			in.addControl(exits)
			loopCaps = loopCaps.Union(exits.AsControl())
			if fl == flowBreak {
				broke = true
				return flowNormal, nil
			}
		}
	})
	if err != nil {
		return flowNormal, err
	}
	var fl flow
	if !broke && len(s.orelse) > 0 {
		fl, err = in.withControl(loopCaps, func() (flow, error) { return in.execBlock(s.orelse) })
		if err != nil {
			return flowNormal, err
		}
	}
	in.loopEnd(s, loopCaps, s.body, s.orelse, nil, outer)
	return fl, nil
}

// containsLoopExit reports a break or continue that belongs to the enclosing loop,
// including one in the else clause of a nested loop.
func containsLoopExit(body []stmt) bool {
	for _, s := range body {
		switch st := s.(type) {
		case *breakStmt, *continueStmt:
			return true
		case *ifStmt:
			if containsLoopExit(st.body) || containsLoopExit(st.orelse) {
				return true
			}
		case *forStmt:
			if containsLoopExit(st.orelse) {
				return true
			}
		case *whileStmt:
			if containsLoopExit(st.orelse) {
				return true
			}
		}
	}
	return false
}

// taintWritten adds c, as a control dependency, to every name the blocks could write and
// to every container reachable from those names, so aliases see it too.
func (in *Interp) taintWritten(c Caps, key cacheKey, blocks ...[]stmt) {
	if !in.strict() || (c.Trusted() && c.Public()) {
		return
	}
	names, ok := in.written[key]
	if !ok {
		names = map[string]bool{}
		for _, b := range blocks {
			collectWritten(b, names)
		}
		in.written[key] = names
	}
	in.taintNames(c, names)
}

// cacheKey names one AST node at one taint site, so the set of names a construct can
// write is computed once per program, not on every run of the construct.
type cacheKey struct {
	site int
	node any
}

const (
	siteIf = iota
	siteLoop
	siteLoopTarget
	siteBool
	siteIfExpr
	siteComp
	siteCompare
)

// taintExprs is taintWritten for mutations inside expressions (a method call in a
// conditional expression, a short-circuit operand or a comprehension).
func (in *Interp) taintExprs(c Caps, key cacheKey, es ...expr) {
	if !in.strict() || (c.Trusted() && c.Public()) {
		return
	}
	names, ok := in.written[key]
	if !ok {
		names = map[string]bool{}
		for _, e := range es {
			collectExprWrites(e, names)
		}
		in.written[key] = names
	}
	in.taintNames(c, names)
}

func (in *Interp) taintNames(c Caps, names map[string]bool) {
	// Trusted, public caps add nothing a policy or reader check can see.
	if !in.strict() || (c.Trusted() && c.Public()) || len(names) == 0 {
		return
	}
	cc := c.AsControl()
	seen := map[any]bool{}
	for n := range names {
		in.nameCaps[n] = in.nameCaps[n].Union(cc)
		v, ok := in.globals[n]
		if !ok {
			continue
		}
		in.globals[n] = v.WithCaps(cc)
		in.deepTaint(v, cc, seen)
	}
}

// deepTaint adds c to every mutable container reachable from v.
func (in *Interp) deepTaint(v Value, c Caps, seen map[any]bool) {
	in.charge(1)
	switch v.kind {
	case KindList, KindTuple:
		if seen[v.list] {
			return
		}
		seen[v.list] = true
		v.list.caps = v.list.caps.Union(c)
		for _, it := range v.list.items {
			in.deepTaint(it, c, seen)
		}
	case KindDict:
		if seen[v.dict] {
			return
		}
		seen[v.dict] = true
		v.dict.caps = v.dict.caps.Union(c)
		for _, h := range v.dict.order {
			in.deepTaint(v.dict.vals[h], c, seen)
		}
	case KindRecord:
		if seen[v.rec] {
			return
		}
		seen[v.rec] = true
		for _, f := range v.rec.Fields {
			in.deepTaint(v.rec.Vals[f], c, seen)
		}
	}
}

var mutatingMethods = map[string]bool{
	"append": true, "extend": true, "insert": true, "pop": true, "remove": true, "clear": true,
	"update": true, "setdefault": true, "sort": true, "reverse": true,
}

func collectWritten(body []stmt, out map[string]bool) {
	for _, s := range body {
		switch st := s.(type) {
		case *assignStmt:
			for _, t := range st.targets {
				collectTargetNames(t, out)
			}
			collectExprWrites(st.val, out)
		case *augAssignStmt:
			collectTargetNames(st.target, out)
			collectExprWrites(st.val, out)
		case *exprStmt:
			collectExprWrites(st.x, out)
		case *ifStmt:
			collectExprWrites(st.test, out)
			collectWritten(st.body, out)
			collectWritten(st.orelse, out)
		case *forStmt:
			collectTargetNames(st.target, out)
			collectExprWrites(st.iter, out)
			collectWritten(st.body, out)
			collectWritten(st.orelse, out)
		case *whileStmt:
			collectExprWrites(st.test, out)
			collectWritten(st.body, out)
			collectWritten(st.orelse, out)
		case *classStmt:
			out[st.name] = true
		}
	}
}

// collectTargetNames adds every name an assignment target writes or mutates. For an
// index target, every name in the container expression counts, because any of them may
// be the container.
func collectTargetNames(t expr, out map[string]bool) {
	switch x := t.(type) {
	case *nameExpr:
		out[x.id] = true
	case *tupleExpr:
		for _, e := range x.elts {
			collectTargetNames(e, out)
		}
	case *listExpr:
		for _, e := range x.elts {
			collectTargetNames(e, out)
		}
	default:
		namesIn(t, out)
	}
}

func namesIn(e expr, out map[string]bool) {
	walkExpr(e, func(x expr) {
		if n, ok := x.(*nameExpr); ok {
			out[n.id] = true
		}
	})
}

// collectExprWrites finds what an expression can mutate: the receivers of mutating
// method calls and the containers of comprehension targets.
func collectExprWrites(e expr, out map[string]bool) {
	walkExpr(e, func(x expr) {
		switch c := x.(type) {
		case *callExpr:
			if a, ok := c.fn.(*attrExpr); ok && mutatingMethods[a.name] {
				namesIn(a.x, out)
			}
		case *listCompExpr:
			for _, g := range c.gens {
				if _, plain := g.target.(*nameExpr); !plain {
					collectTargetNames(g.target, out)
				}
			}
		case *dictCompExpr:
			for _, g := range c.gens {
				if _, plain := g.target.(*nameExpr); !plain {
					collectTargetNames(g.target, out)
				}
			}
		}
	})
}

func walkExpr(e expr, f func(expr)) {
	if e == nil {
		return
	}
	f(e)
	switch x := e.(type) {
	case *fstrExpr:
		for _, p := range x.parts {
			walkExpr(p.expr, f)
		}
	case *listExpr:
		for _, el := range x.elts {
			walkExpr(el, f)
		}
	case *tupleExpr:
		for _, el := range x.elts {
			walkExpr(el, f)
		}
	case *dictExpr:
		for i := range x.keys {
			walkExpr(x.keys[i], f)
			walkExpr(x.vals[i], f)
		}
	case *listCompExpr:
		walkExpr(x.elt, f)
		for _, g := range x.gens {
			walkExpr(g.target, f)
			walkExpr(g.iter, f)
			for _, c := range g.ifs {
				walkExpr(c, f)
			}
		}
	case *dictCompExpr:
		walkExpr(x.key, f)
		walkExpr(x.val, f)
		for _, g := range x.gens {
			walkExpr(g.target, f)
			walkExpr(g.iter, f)
			for _, c := range g.ifs {
				walkExpr(c, f)
			}
		}
	case *binExpr:
		walkExpr(x.l, f)
		walkExpr(x.r, f)
	case *unaryExpr:
		walkExpr(x.x, f)
	case *boolExpr:
		for _, v := range x.vals {
			walkExpr(v, f)
		}
	case *compareExpr:
		walkExpr(x.l, f)
		for _, r := range x.rights {
			walkExpr(r, f)
		}
	case *ifExpr:
		walkExpr(x.test, f)
		walkExpr(x.body, f)
		walkExpr(x.orelse, f)
	case *callExpr:
		walkExpr(x.fn, f)
		for _, a := range x.args {
			walkExpr(a, f)
		}
		for _, k := range x.kwargs {
			walkExpr(k.val, f)
		}
	case *attrExpr:
		walkExpr(x.x, f)
	case *indexExpr:
		walkExpr(x.x, f)
		walkExpr(x.index, f)
	case *sliceExpr:
		walkExpr(x.lo, f)
		walkExpr(x.hi, f)
		walkExpr(x.step, f)
	}
}

// assign binds v to target. The control context joins the value, so a variable written
// inside a branch depends on the branch condition.
func (in *Interp) assign(target expr, v Value) error {
	v = v.WithCaps(in.ctl)
	switch t := target.(type) {
	case *nameExpr:
		if _, isTool := in.tools[t.id]; isTool {
			return errorf("NameError", Caps{}, "cannot assign to tool name %s", t.id)
		}
		if _, isBuiltin := in.builtins[t.id]; isBuiltin {
			return errorf("NameError", Caps{}, "cannot assign to builtin name %s", t.id)
		}
		if in.host[t.id] {
			return errorf("NameError", Caps{}, "cannot assign to host class %s", t.id)
		}
		if len(in.scopes) > 0 {
			in.scopes[len(in.scopes)-1][t.id] = v
			return nil
		}
		in.globals[t.id] = v
		in.nameCaps[t.id] = in.nameCaps[t.id].Union(in.ctl)
		return nil
	case *tupleExpr, *listExpr:
		var elts []expr
		if te, ok := t.(*tupleExpr); ok {
			elts = te.elts
		} else {
			elts = t.(*listExpr).elts
		}
		in.mayRaise(v.Caps())
		items, err := in.iterate(v)
		if err != nil {
			return err
		}
		if len(items) != len(elts) {
			return errorf("ValueError", v.Caps(), "cannot unpack %d values into %d names", len(items), len(elts))
		}
		for i, e := range elts {
			if err := in.assign(e, items[i].WithCaps(v.Caps())); err != nil {
				return err
			}
		}
		return nil
	case *indexExpr:
		cont, err := in.eval(t.x)
		if err != nil {
			return err
		}
		idx, err := in.eval(t.index)
		if err != nil {
			return err
		}
		in.mayRaise(cont.Caps().Union(in.deep(idx)).Union(in.deep(v)))
		if err := in.checkNoCycle(cont, v); err != nil {
			return err
		}
		switch cont.kind {
		case KindList:
			i, err := in.listIndex(cont, idx)
			if err != nil {
				return err
			}
			cont.list.items[i] = v
			// Which element changed depends on the index, and which list changed depends
			// on how the reference to it was chosen.
			cont.list.caps = cont.list.caps.Union(in.deep(idx)).Union(cont.caps).Union(in.ctl)
			in.heapTaint(cont.caps)
			return nil
		case KindDict:
			if _, ok := hashKey(idx); !ok {
				return errorf("TypeError", in.deep(idx), "unhashable type: %s", idx.TypeName())
			}
			if _, exists := cont.dict.get(idx); !exists {
				if err := in.checkSize(len(cont.dict.order) + 1); err != nil {
					return err
				}
			}
			cont.dict.set(idx, v)
			cont.dict.caps = cont.dict.caps.Union(in.deep(idx)).Union(cont.caps).Union(in.ctl)
			in.heapTaint(cont.caps)
			return nil
		}
		return errorf("TypeError", cont.Caps(), "'%s' object does not support item assignment", cont.TypeName())
	}
	return errorf("SyntaxError", Caps{}, "cannot assign to expression")
}

func (in *Interp) lookup(name string, line int) (Value, error) {
	for i := len(in.scopes) - 1; i >= 0; i-- {
		if v, ok := in.scopes[i][name]; ok {
			return v, nil
		}
	}
	if v, ok := in.globals[name]; ok {
		// In a run where the branch that defined it did not run, this lookup fails.
		in.mayRaise(in.nameCaps[name])
		return v, nil
	}
	if t, ok := in.tools[name]; ok {
		return Value{kind: KindFunc, fn: &callable{name: name, tool: t}, caps: CodeCaps}, nil
	}
	if v, ok := in.builtins[name]; ok {
		return v, nil
	}
	// A name that a tainted branch could have defined is missing because of that
	// branch, so the error depends on its condition.
	return None, &Error{Type: "NameError", Msg: fmt.Sprintf("name '%s' is not defined", name), Line: line, Caps: in.nameCaps[name]}
}

// Limits on runtime sizes.
const (
	maxCollection = 100_000
	maxStrBytes   = 1 << 20
	maxIntBits    = 8192
)

func (in *Interp) checkSize(n int) error {
	if n > maxCollection {
		return errorf("LimitError", Caps{}, "collection is too large")
	}
	return nil
}

// checkNoCycle refuses to put v inside container c when v already reaches c, so no
// value is ever self-referential.
func (in *Interp) checkNoCycle(c, v Value) error {
	var target any
	switch c.kind {
	case KindList, KindTuple:
		target = c.list
	case KindDict:
		target = c.dict
	default:
		return nil
	}
	if reaches(v, target, map[any]bool{}) {
		return errorf("ValueError", c.Caps().Union(in.deep(v)), "a container cannot contain itself")
	}
	return nil
}

func reaches(v Value, target any, seen map[any]bool) bool {
	switch v.kind {
	case KindList, KindTuple:
		if v.list == target {
			return true
		}
		if seen[v.list] {
			return false
		}
		seen[v.list] = true
		for _, it := range v.list.items {
			if reaches(it, target, seen) {
				return true
			}
		}
	case KindDict:
		if v.dict == target {
			return true
		}
		if seen[v.dict] {
			return false
		}
		seen[v.dict] = true
		for _, h := range v.dict.order {
			if reaches(v.dict.vals[h], target, seen) || reaches(v.dict.keys[h], target, seen) {
				return true
			}
		}
	case KindRecord:
		if seen[v.rec] {
			return false
		}
		seen[v.rec] = true
		for _, f := range v.rec.Fields {
			if reaches(v.rec.Vals[f], target, seen) {
				return true
			}
		}
	}
	return false
}

// heapTaint handles a mutation made through a reference whose choice depended on data
// (ref holds the caps of that choice). The mutated object already got ref; but the
// objects that could have been chosen instead are left unchanged, and their unchanged
// state also reveals the choice. The interpreter cannot know which objects were the
// alternatives, so every container reachable from a live variable gets ref.
func (in *Interp) heapTaint(ref Caps) {
	if !in.strict() || (ref.Trusted() && ref.Public()) {
		return
	}
	cc := ref.AsControl()
	seen := map[any]bool{}
	for _, v := range in.globals {
		in.deepTaint(v, cc, seen)
	}
	for _, sc := range in.scopes {
		for _, v := range sc {
			in.deepTaint(v, cc, seen)
		}
	}
}

// stmtsMayFail reports whether running body could raise an error other than a limit.
// Only pass, break, continue, imports and assignments of literals to names are safe.
func stmtsMayFail(body []stmt) bool {
	for _, s := range body {
		switch st := s.(type) {
		case *passStmt, *breakStmt, *continueStmt, *importStmt:
		case *assignStmt:
			for _, t := range st.targets {
				if _, ok := t.(*nameExpr); !ok {
					return true
				}
			}
			if exprMayFail(st.val) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// exprMayFail reports whether evaluating e could raise an error other than a limit.
// Literals and containers of literals are safe; everything else may fail.
func exprMayFail(e expr) bool {
	switch x := e.(type) {
	case nil:
		return false
	case *constExpr:
		return false
	case *listExpr:
		for _, el := range x.elts {
			if exprMayFail(el) {
				return true
			}
		}
		return false
	case *tupleExpr:
		for _, el := range x.elts {
			if exprMayFail(el) {
				return true
			}
		}
		return false
	}
	return true
}

// Bind sets a global variable before a program runs, such as a plan template's slot. The
// name must be a plain identifier that is not a tool, a builtin or a host class.
func (in *Interp) Bind(name string, v Value) error {
	if !identRe.MatchString(name) || reservedWords[name] {
		return fmt.Errorf("capflow: %q is not a variable name", name)
	}
	if _, ok := in.tools[name]; ok {
		return fmt.Errorf("capflow: %q is a tool", name)
	}
	if _, ok := in.builtins[name]; ok || in.host[name] {
		return fmt.Errorf("capflow: %q is taken", name)
	}
	in.globals[name] = v
	in.nameCaps[name] = Caps{}
	return nil
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
