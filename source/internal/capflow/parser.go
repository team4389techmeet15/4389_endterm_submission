package capflow

import (
	"fmt"
	"math/big"
	"strings"
)

// Parse parses a program in the supported Python subset. Constructs outside the subset
// are a SyntaxError that names the construct, so the P-LLM can rewrite the program.
func Parse(src string) ([]stmt, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	var out []stmt
	for p.peek().kind != tEOF {
		if p.peek().kind == tNewline {
			p.next()
			continue
		}
		ss, err := p.statement()
		if err != nil {
			return nil, err
		}
		out = append(out, ss...)
	}
	return out, nil
}

type parser struct {
	toks  []token
	i     int
	depth int
}

func (p *parser) peek() token { return p.toks[p.i] }
func (p *parser) peekN(n int) token {
	if p.i+n < len(p.toks) {
		return p.toks[p.i+n]
	}
	return p.toks[len(p.toks)-1]
}
func (p *parser) next() token {
	t := p.toks[p.i]
	if p.i < len(p.toks)-1 {
		p.i++
	}
	return t
}

func (p *parser) isOp(op string) bool {
	t := p.peek()
	return t.kind == tOp && t.val == op
}

func (p *parser) isKw(kw string) bool {
	t := p.peek()
	return t.kind == tName && t.val == kw
}

func (p *parser) errf(t token, format string, a ...any) error {
	return &Error{Type: "SyntaxError", Msg: fmt.Sprintf(format, a...), Line: t.line}
}

func (p *parser) expectOp(op string) (token, error) {
	t := p.next()
	if t.kind != tOp || t.val != op {
		return t, p.errf(t, "expected %q, found %s", op, t)
	}
	return t, nil
}

func (p *parser) expectNewline() error {
	t := p.next()
	if t.kind != tNewline && t.kind != tEOF {
		return p.errf(t, "expected end of line, found %s", t)
	}
	return nil
}

func (p *parser) enter(t token) error {
	p.depth++
	if p.depth > maxNesting*4 {
		return p.errf(t, "expression is too deeply nested")
	}
	return nil
}

func (p *parser) leave() { p.depth-- }

var unsupportedKeywords = map[string]string{
	"def":      "function definitions are not supported; write the steps inline",
	"lambda":   "lambda is not supported",
	"return":   "return is not supported; the program runs top to bottom",
	"try":      "try/except is not supported; errors are reported back to you",
	"except":   "try/except is not supported",
	"raise":    "raise is not supported",
	"with":     "with is not supported",
	"global":   "global is not supported",
	"nonlocal": "nonlocal is not supported",
	"del":      "del is not supported",
	"yield":    "yield is not supported",
	"async":    "async is not supported",
	"await":    "await is not supported",
	"assert":   "assert is not supported; use if",
	"exec":     "exec is not supported",
	"eval":     "eval is not supported",
}

var reservedWords = map[string]bool{
	"and": true, "or": true, "not": true, "in": true, "is": true, "if": true, "else": true,
	"elif": true, "for": true, "while": true, "break": true, "continue": true, "pass": true,
	"class": true, "import": true, "from": true, "as": true, "None": true, "True": true, "False": true,
}

func (p *parser) statement() ([]stmt, error) {
	t := p.peek()
	if t.kind == tIndent {
		return nil, &Error{Type: "IndentationError", Msg: "unexpected indent", Line: t.line}
	}
	if t.kind == tName {
		if msg, bad := unsupportedKeywords[t.val]; bad && t.val != "exec" && t.val != "eval" {
			return nil, p.errf(t, "%s", msg)
		}
		switch t.val {
		case "if":
			s, err := p.ifStatement()
			return []stmt{s}, err
		case "for":
			s, err := p.forStatement()
			return []stmt{s}, err
		case "while":
			s, err := p.whileStatement()
			return []stmt{s}, err
		case "class":
			s, err := p.classStatement()
			return []stmt{s}, err
		}
	}
	return p.simpleStatements()
}

func (p *parser) simpleStatements() ([]stmt, error) {
	var out []stmt
	for {
		s, err := p.smallStatement()
		if err != nil {
			return nil, err
		}
		if s != nil {
			out = append(out, s)
		}
		if p.isOp(";") {
			p.next()
			if p.peek().kind == tNewline || p.peek().kind == tEOF {
				break
			}
			continue
		}
		break
	}
	return out, p.expectNewline()
}

func (p *parser) smallStatement() (stmt, error) {
	t := p.peek()
	if t.kind == tName {
		switch t.val {
		case "pass":
			p.next()
			return &passStmt{pos{t.line}}, nil
		case "break":
			p.next()
			return &breakStmt{pos{t.line}}, nil
		case "continue":
			p.next()
			return &continueStmt{pos{t.line}}, nil
		case "import", "from":
			return p.importStatement()
		}
	}
	first, err := p.testListStarless()
	if err != nil {
		return nil, err
	}
	switch {
	case p.isOp("="):
		targets := []expr{first}
		var val expr
		for p.isOp("=") {
			p.next()
			e, err := p.testListStarless()
			if err != nil {
				return nil, err
			}
			targets = append(targets, e)
		}
		val = targets[len(targets)-1]
		targets = targets[:len(targets)-1]
		for _, tg := range targets {
			if err := checkTarget(tg); err != nil {
				return nil, err
			}
		}
		return &assignStmt{pos{t.line}, targets, val}, nil
	case p.isOp(":"):
		// Annotated assignment: x: int = 5, or a bare annotation, which does nothing.
		if _, ok := first.(*nameExpr); !ok {
			return nil, p.errf(t, "only a plain name may be annotated")
		}
		p.next()
		if _, err := p.test(); err != nil {
			return nil, err
		}
		if !p.isOp("=") {
			return &passStmt{pos{t.line}}, nil
		}
		p.next()
		val, err := p.testListStarless()
		if err != nil {
			return nil, err
		}
		return &assignStmt{pos{t.line}, []expr{first}, val}, nil
	}
	if op := p.peek(); op.kind == tOp && len(op.val) >= 2 && strings.HasSuffix(op.val, "=") &&
		op.val != "==" && op.val != "!=" && op.val != "<=" && op.val != ">=" {
		if op.val == ":=" {
			return nil, p.errf(op, "the walrus operator is not supported")
		}
		p.next()
		switch first.(type) {
		case *nameExpr, *indexExpr:
		default:
			return nil, p.errf(op, "invalid target for augmented assignment")
		}
		val, err := p.testListStarless()
		if err != nil {
			return nil, err
		}
		return &augAssignStmt{pos{t.line}, first, strings.TrimSuffix(op.val, "="), val}, nil
	}
	return &exprStmt{pos{t.line}, first}, nil
}

func checkTarget(e expr) error {
	switch x := e.(type) {
	case *nameExpr:
		if reservedWords[x.id] {
			return &Error{Type: "SyntaxError", Msg: "cannot assign to " + x.id, Line: x.line()}
		}
		return nil
	case *indexExpr:
		return nil
	case *attrExpr:
		return &Error{Type: "SyntaxError", Msg: "assigning to an attribute is not supported; objects are read-only", Line: x.line()}
	case *tupleExpr:
		for _, el := range x.elts {
			if err := checkTarget(el); err != nil {
				return err
			}
		}
		return nil
	case *listExpr:
		for _, el := range x.elts {
			if err := checkTarget(el); err != nil {
				return err
			}
		}
		return nil
	}
	return &Error{Type: "SyntaxError", Msg: "cannot assign to expression", Line: e.line()}
}

// allowedImports are modules whose names the program may import. Importing them does
// nothing: BaseModel, Field and the typing names are already available.
var allowedImports = map[string]bool{"pydantic": true, "typing": true, "decimal": true, "__future__": true}

func (p *parser) importStatement() (stmt, error) {
	t := p.next()
	mod, err := p.dottedName()
	if err != nil {
		return nil, err
	}
	if !allowedImports[strings.SplitN(mod, ".", 2)[0]] {
		return nil, p.errf(t, "import of %q is not allowed; only pydantic, typing and decimal names may be imported", mod)
	}
	if t.val == "from" {
		if !p.isKw("import") {
			return nil, p.errf(p.peek(), "expected import")
		}
		p.next()
		paren := p.isOp("(")
		if paren {
			p.next()
		}
		for {
			n := p.next()
			if n.kind != tName && !(n.kind == tOp && n.val == "*") {
				return nil, p.errf(n, "expected a name to import")
			}
			if p.isKw("as") {
				return nil, p.errf(p.peek(), "import ... as is not supported")
			}
			if !p.isOp(",") {
				break
			}
			p.next()
			if paren && p.isOp(")") {
				break
			}
		}
		if paren {
			if _, err := p.expectOp(")"); err != nil {
				return nil, err
			}
		}
	} else if p.isKw("as") {
		return nil, p.errf(p.peek(), "import ... as is not supported")
	}
	return &importStmt{pos{t.line}}, nil
}

func (p *parser) dottedName() (string, error) {
	t := p.next()
	if t.kind != tName {
		return "", p.errf(t, "expected a module name")
	}
	name := t.val
	for p.isOp(".") {
		p.next()
		n := p.next()
		if n.kind != tName {
			return "", p.errf(n, "expected a module name")
		}
		name += "." + n.val
	}
	return name, nil
}

func (p *parser) block() ([]stmt, error) {
	if _, err := p.expectOp(":"); err != nil {
		return nil, err
	}
	if p.peek().kind != tNewline {
		return p.simpleStatements()
	}
	p.next()
	t := p.next()
	if t.kind != tIndent {
		return nil, &Error{Type: "IndentationError", Msg: "expected an indented block", Line: t.line}
	}
	if err := p.enter(t); err != nil {
		return nil, err
	}
	defer p.leave()
	var out []stmt
	for p.peek().kind != tDedent && p.peek().kind != tEOF {
		if p.peek().kind == tNewline {
			p.next()
			continue
		}
		ss, err := p.statement()
		if err != nil {
			return nil, err
		}
		out = append(out, ss...)
	}
	p.next()
	return out, nil
}

func (p *parser) ifStatement() (stmt, error) {
	t := p.next() // if / elif
	test, err := p.test()
	if err != nil {
		return nil, err
	}
	body, err := p.block()
	if err != nil {
		return nil, err
	}
	s := &ifStmt{pos: pos{t.line}, test: test, body: body}
	switch {
	case p.isKw("elif"):
		e, err := p.ifStatement()
		if err != nil {
			return nil, err
		}
		s.orelse = []stmt{e}
	case p.isKw("else"):
		p.next()
		if s.orelse, err = p.block(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (p *parser) forStatement() (stmt, error) {
	t := p.next()
	target, err := p.targetList()
	if err != nil {
		return nil, err
	}
	if !p.isKw("in") {
		return nil, p.errf(p.peek(), "expected 'in'")
	}
	p.next()
	iter, err := p.testListStarless()
	if err != nil {
		return nil, err
	}
	body, err := p.block()
	if err != nil {
		return nil, err
	}
	s := &forStmt{pos: pos{t.line}, target: target, iter: iter, body: body}
	if p.isKw("else") {
		p.next()
		if s.orelse, err = p.block(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (p *parser) whileStatement() (stmt, error) {
	t := p.next()
	test, err := p.test()
	if err != nil {
		return nil, err
	}
	body, err := p.block()
	if err != nil {
		return nil, err
	}
	s := &whileStmt{pos: pos{t.line}, test: test, body: body}
	if p.isKw("else") {
		p.next()
		if s.orelse, err = p.block(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// targetList parses for-loop and comprehension targets: names and tuples of names.
func (p *parser) targetList() (expr, error) {
	t := p.peek()
	var elts []expr
	for {
		e, err := p.bitOr()
		if err != nil {
			return nil, err
		}
		elts = append(elts, e)
		if !p.isOp(",") {
			break
		}
		p.next()
		if p.isKw("in") {
			break
		}
	}
	var target expr = elts[0]
	if len(elts) > 1 {
		target = &tupleExpr{pos{t.line}, elts}
	}
	return target, checkTarget(target)
}

func (p *parser) classStatement() (stmt, error) {
	t := p.next()
	n := p.next()
	if n.kind != tName || reservedWords[n.val] {
		return nil, p.errf(n, "expected a class name")
	}
	if p.isOp("(") {
		p.next()
		for !p.isOp(")") {
			b := p.next()
			if b.kind != tName || (b.val != "BaseModel" && b.val != "object") {
				return nil, p.errf(b, "a class may only extend BaseModel")
			}
			if p.isOp(",") {
				p.next()
			}
		}
		p.next()
	}
	if _, err := p.expectOp(":"); err != nil {
		return nil, err
	}
	if err := p.expectNewline(); err != nil {
		return nil, err
	}
	if p.next().kind != tIndent {
		return nil, &Error{Type: "IndentationError", Msg: "expected an indented class body", Line: t.line}
	}
	cs := &classStmt{pos: pos{t.line}, name: n.val}
	for p.peek().kind != tDedent && p.peek().kind != tEOF {
		ft := p.peek()
		switch {
		case ft.kind == tNewline:
			p.next()
			continue
		case ft.kind == tString:
			p.next()
			if len(cs.fields) == 0 {
				cs.doc = ft.val
			} else {
				cs.fields[len(cs.fields)-1].desc = ft.val
			}
		case ft.kind == tName && ft.val == "pass":
			p.next()
		case ft.kind == tName && ft.val == "def":
			return nil, p.errf(ft, "methods are not supported in classes; declare fields only")
		case ft.kind == tName:
			p.next()
			if _, err := p.expectOp(":"); err != nil {
				return nil, p.errf(ft, "a class body may only declare fields as 'name: type'")
			}
			annot, err := p.test()
			if err != nil {
				return nil, err
			}
			f := classField{name: ft.val, annot: annot}
			if p.isOp("=") {
				p.next()
				d, err := p.test()
				if err != nil {
					return nil, err
				}
				desc, ok := fieldDescription(d)
				if !ok {
					return nil, p.errf(ft, "a field default may only be Field(description=\"...\")")
				}
				f.desc = desc
			}
			cs.fields = append(cs.fields, f)
		default:
			return nil, p.errf(ft, "a class body may only declare fields as 'name: type'")
		}
		if err := p.expectNewline(); err != nil {
			return nil, err
		}
	}
	p.next()
	if len(cs.fields) == 0 {
		return nil, p.errf(t, "class %s declares no fields", cs.name)
	}
	return cs, nil
}

func fieldDescription(e expr) (string, bool) {
	c, ok := e.(*callExpr)
	if !ok {
		return "", false
	}
	if n, ok := c.fn.(*nameExpr); !ok || n.id != "Field" {
		return "", false
	}
	for _, a := range c.args {
		// Field(...) with Ellipsis or nothing else is the "required" marker.
		if n, ok := a.(*nameExpr); !ok || n.id != "..." {
			return "", false
		}
	}
	desc := ""
	for _, kw := range c.kwargs {
		if kw.name != "description" {
			return "", false
		}
		s, ok := kw.val.(*constExpr)
		if !ok || s.val.kind != KindStr {
			return "", false
		}
		desc = s.val.s
	}
	return desc, true
}

// Expressions.

// testListStarless parses one test or a bare tuple "a, b".
func (p *parser) testListStarless() (expr, error) {
	t := p.peek()
	e, err := p.test()
	if err != nil {
		return nil, err
	}
	if !p.isOp(",") {
		return e, nil
	}
	elts := []expr{e}
	for p.isOp(",") {
		p.next()
		if p.startsExpr() {
			e, err := p.test()
			if err != nil {
				return nil, err
			}
			elts = append(elts, e)
		} else {
			break
		}
	}
	return &tupleExpr{pos{t.line}, elts}, nil
}

func (p *parser) startsExpr() bool {
	t := p.peek()
	switch t.kind {
	case tName:
		switch t.val {
		case "in", "if", "else", "for", "and", "or", "is", "as":
			return false
		}
		return true
	case tNumber, tString:
		return true
	case tOp:
		switch t.val {
		case "(", "[", "{", "-", "+", "~", "...":
			return true
		}
	}
	return false
}

func (p *parser) test() (expr, error) {
	t := p.peek()
	if err := p.enter(t); err != nil {
		return nil, err
	}
	defer p.leave()
	if t.kind == tName {
		if msg, bad := unsupportedKeywords[t.val]; bad && (t.val == "lambda" || t.val == "await" || t.val == "yield") {
			return nil, p.errf(t, "%s", msg)
		}
	}
	e, err := p.orTest()
	if err != nil {
		return nil, err
	}
	if p.isKw("if") {
		p.next()
		cond, err := p.orTest()
		if err != nil {
			return nil, err
		}
		if !p.isKw("else") {
			return nil, p.errf(p.peek(), "expected 'else' in conditional expression")
		}
		p.next()
		orelse, err := p.test()
		if err != nil {
			return nil, err
		}
		return &ifExpr{pos{t.line}, cond, e, orelse}, nil
	}
	return e, nil
}

func (p *parser) orTest() (expr, error) {
	t := p.peek()
	e, err := p.andTest()
	if err != nil {
		return nil, err
	}
	if !p.isKw("or") {
		return e, nil
	}
	vals := []expr{e}
	for p.isKw("or") {
		p.next()
		x, err := p.andTest()
		if err != nil {
			return nil, err
		}
		vals = append(vals, x)
	}
	return &boolExpr{pos{t.line}, "or", vals}, nil
}

func (p *parser) andTest() (expr, error) {
	t := p.peek()
	e, err := p.notTest()
	if err != nil {
		return nil, err
	}
	if !p.isKw("and") {
		return e, nil
	}
	vals := []expr{e}
	for p.isKw("and") {
		p.next()
		x, err := p.notTest()
		if err != nil {
			return nil, err
		}
		vals = append(vals, x)
	}
	return &boolExpr{pos{t.line}, "and", vals}, nil
}

func (p *parser) notTest() (expr, error) {
	t := p.peek()
	if p.isKw("not") {
		p.next()
		if err := p.enter(t); err != nil {
			return nil, err
		}
		defer p.leave()
		x, err := p.notTest()
		if err != nil {
			return nil, err
		}
		return &unaryExpr{pos{t.line}, "not", x}, nil
	}
	return p.comparison()
}

func (p *parser) compOp() (string, bool) {
	t := p.peek()
	if t.kind == tOp {
		switch t.val {
		case "<", ">", "==", ">=", "<=", "!=":
			p.next()
			return t.val, true
		}
		return "", false
	}
	if t.kind != tName {
		return "", false
	}
	switch t.val {
	case "in":
		p.next()
		return "in", true
	case "not":
		if n := p.peekN(1); n.kind == tName && n.val == "in" {
			p.next()
			p.next()
			return "not in", true
		}
	case "is":
		p.next()
		if p.isKw("not") {
			p.next()
			return "is not", true
		}
		return "is", true
	}
	return "", false
}

func (p *parser) comparison() (expr, error) {
	t := p.peek()
	e, err := p.bitOr()
	if err != nil {
		return nil, err
	}
	var ops []string
	var rights []expr
	for {
		op, ok := p.compOp()
		if !ok {
			break
		}
		r, err := p.bitOr()
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
		rights = append(rights, r)
	}
	if len(ops) == 0 {
		return e, nil
	}
	return &compareExpr{pos{t.line}, e, ops, rights}, nil
}

func (p *parser) binaryLevel(ops []string, sub func() (expr, error)) (expr, error) {
	t := p.peek()
	e, err := sub()
	if err != nil {
		return nil, err
	}
	for {
		tk := p.peek()
		if tk.kind != tOp {
			return e, nil
		}
		found := false
		for _, o := range ops {
			if tk.val == o {
				found = true
				break
			}
		}
		if !found {
			return e, nil
		}
		p.next()
		r, err := sub()
		if err != nil {
			return nil, err
		}
		e = &binExpr{pos{t.line}, tk.val, e, r}
	}
}

func (p *parser) bitOr() (expr, error)  { return p.binaryLevel([]string{"|"}, p.bitXor) }
func (p *parser) bitXor() (expr, error) { return p.binaryLevel([]string{"^"}, p.bitAnd) }
func (p *parser) bitAnd() (expr, error) { return p.binaryLevel([]string{"&"}, p.arith) }
func (p *parser) arith() (expr, error)  { return p.binaryLevel([]string{"+", "-"}, p.term) }
func (p *parser) term() (expr, error) {
	return p.binaryLevel([]string{"*", "/", "//", "%"}, p.factor)
}

func (p *parser) factor() (expr, error) {
	t := p.peek()
	if t.kind == tOp && (t.val == "-" || t.val == "+" || t.val == "~") {
		if t.val == "~" {
			return nil, p.errf(t, "the ~ operator is not supported")
		}
		p.next()
		if err := p.enter(t); err != nil {
			return nil, err
		}
		defer p.leave()
		x, err := p.factor()
		if err != nil {
			return nil, err
		}
		return &unaryExpr{pos{t.line}, t.val, x}, nil
	}
	return p.power()
}

func (p *parser) power() (expr, error) {
	t := p.peek()
	e, err := p.primary()
	if err != nil {
		return nil, err
	}
	if p.isOp("**") {
		p.next()
		r, err := p.factor()
		if err != nil {
			return nil, err
		}
		return &binExpr{pos{t.line}, "**", e, r}, nil
	}
	return e, nil
}

func (p *parser) primary() (expr, error) {
	e, err := p.atom()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		switch {
		case p.isOp("("):
			p.next()
			c, err := p.callArgs(e, t)
			if err != nil {
				return nil, err
			}
			e = c
		case p.isOp("["):
			p.next()
			idx, err := p.subscript()
			if err != nil {
				return nil, err
			}
			if _, err := p.expectOp("]"); err != nil {
				return nil, err
			}
			e = &indexExpr{pos{t.line}, e, idx}
		case p.isOp("."):
			p.next()
			n := p.next()
			if n.kind != tName {
				return nil, p.errf(n, "expected an attribute name")
			}
			if strings.HasPrefix(n.val, "__") {
				return nil, p.errf(n, "dunder attributes are not accessible")
			}
			e = &attrExpr{pos{t.line}, e, n.val}
		default:
			return e, nil
		}
	}
}

func (p *parser) callArgs(fn expr, t token) (expr, error) {
	c := &callExpr{pos: pos{t.line}, fn: fn}
	for !p.isOp(")") {
		if p.isOp("*") || p.isOp("**") {
			return nil, p.errf(p.peek(), "*args and **kwargs are not supported")
		}
		if n := p.peek(); n.kind == tName && p.peekN(1).kind == tOp && p.peekN(1).val == "=" {
			p.next()
			p.next()
			v, err := p.test()
			if err != nil {
				return nil, err
			}
			for _, kw := range c.kwargs {
				if kw.name == n.val {
					return nil, p.errf(n, "keyword argument repeated: %s", n.val)
				}
			}
			c.kwargs = append(c.kwargs, keyword{n.val, v})
		} else {
			if len(c.kwargs) > 0 {
				return nil, p.errf(p.peek(), "positional argument follows keyword argument")
			}
			v, err := p.test()
			if err != nil {
				return nil, err
			}
			if p.isKw("for") {
				// Generator expression as the only argument: treated as a list.
				gens, err := p.compFors()
				if err != nil {
					return nil, err
				}
				v = &listCompExpr{pos{v.line()}, v, gens}
			}
			c.args = append(c.args, v)
		}
		if !p.isOp(",") {
			break
		}
		p.next()
	}
	if _, err := p.expectOp(")"); err != nil {
		return nil, err
	}
	return c, nil
}

func (p *parser) subscript() (expr, error) {
	t := p.peek()
	parseSlice := func(lo expr) (expr, error) {
		s := &sliceExpr{pos: pos{t.line}, lo: lo}
		p.next() // ':'
		if !p.isOp("]") && !p.isOp(":") {
			hi, err := p.test()
			if err != nil {
				return nil, err
			}
			s.hi = hi
		}
		if p.isOp(":") {
			p.next()
			if !p.isOp("]") {
				st, err := p.test()
				if err != nil {
					return nil, err
				}
				s.step = st
			}
		}
		return s, nil
	}
	if p.isOp(":") {
		return parseSlice(nil)
	}
	e, err := p.test()
	if err != nil {
		return nil, err
	}
	if p.isOp(":") {
		return parseSlice(e)
	}
	if p.isOp(",") {
		elts := []expr{e}
		for p.isOp(",") {
			p.next()
			if p.isOp("]") {
				break
			}
			x, err := p.test()
			if err != nil {
				return nil, err
			}
			elts = append(elts, x)
		}
		return &tupleExpr{pos{t.line}, elts}, nil
	}
	return e, nil
}

func (p *parser) compFors() ([]compFor, error) {
	var gens []compFor
	for p.isKw("for") {
		p.next()
		target, err := p.targetList()
		if err != nil {
			return nil, err
		}
		if !p.isKw("in") {
			return nil, p.errf(p.peek(), "expected 'in'")
		}
		p.next()
		iter, err := p.orTest()
		if err != nil {
			return nil, err
		}
		g := compFor{target: target, iter: iter}
		for p.isKw("if") {
			p.next()
			c, err := p.orTest()
			if err != nil {
				return nil, err
			}
			g.ifs = append(g.ifs, c)
		}
		gens = append(gens, g)
	}
	return gens, nil
}

func (p *parser) atom() (expr, error) {
	t := p.next()
	switch t.kind {
	case tName:
		switch t.val {
		case "True":
			return &constExpr{pos{t.line}, Bool(true)}, nil
		case "False":
			return &constExpr{pos{t.line}, Bool(false)}, nil
		case "None":
			return &constExpr{pos{t.line}, None}, nil
		}
		if msg, bad := unsupportedKeywords[t.val]; bad {
			return nil, p.errf(t, "%s", msg)
		}
		if reservedWords[t.val] {
			return nil, p.errf(t, "unexpected %q", t.val)
		}
		if strings.HasPrefix(t.val, "__") {
			return nil, p.errf(t, "dunder names are not accessible")
		}
		return &nameExpr{pos{t.line}, t.val}, nil
	case tNumber:
		v, err := parseNumber(t.val)
		if err != nil {
			return nil, p.errf(t, "invalid number %q", t.val)
		}
		return &constExpr{pos{t.line}, v}, nil
	case tString:
		return p.stringAtom(t)
	case tOp:
		switch t.val {
		case "...":
			return &nameExpr{pos{t.line}, "..."}, nil
		case "(":
			if p.isOp(")") {
				p.next()
				return &tupleExpr{pos{t.line}, nil}, nil
			}
			e, err := p.test()
			if err != nil {
				return nil, err
			}
			if p.isKw("for") {
				gens, err := p.compFors()
				if err != nil {
					return nil, err
				}
				if _, err := p.expectOp(")"); err != nil {
					return nil, err
				}
				return &listCompExpr{pos{t.line}, e, gens}, nil
			}
			if p.isOp(",") {
				elts := []expr{e}
				for p.isOp(",") {
					p.next()
					if p.isOp(")") {
						break
					}
					x, err := p.test()
					if err != nil {
						return nil, err
					}
					elts = append(elts, x)
				}
				e = &tupleExpr{pos{t.line}, elts}
			}
			if _, err := p.expectOp(")"); err != nil {
				return nil, err
			}
			return e, nil
		case "[":
			if p.isOp("]") {
				p.next()
				return &listExpr{pos{t.line}, nil}, nil
			}
			first, err := p.test()
			if err != nil {
				return nil, err
			}
			if p.isKw("for") {
				gens, err := p.compFors()
				if err != nil {
					return nil, err
				}
				if _, err := p.expectOp("]"); err != nil {
					return nil, err
				}
				return &listCompExpr{pos{t.line}, first, gens}, nil
			}
			elts := []expr{first}
			for p.isOp(",") {
				p.next()
				if p.isOp("]") {
					break
				}
				x, err := p.test()
				if err != nil {
					return nil, err
				}
				elts = append(elts, x)
			}
			if _, err := p.expectOp("]"); err != nil {
				return nil, err
			}
			return &listExpr{pos{t.line}, elts}, nil
		case "{":
			return p.dictAtom(t)
		}
	}
	return nil, p.errf(t, "unexpected %s", t)
}

func (p *parser) dictAtom(t token) (expr, error) {
	d := &dictExpr{pos: pos{t.line}}
	if p.isOp("}") {
		p.next()
		return d, nil
	}
	k, err := p.test()
	if err != nil {
		return nil, err
	}
	if !p.isOp(":") {
		return nil, p.errf(p.peek(), "sets are not supported; use a list")
	}
	p.next()
	v, err := p.test()
	if err != nil {
		return nil, err
	}
	if p.isKw("for") {
		gens, err := p.compFors()
		if err != nil {
			return nil, err
		}
		if _, err := p.expectOp("}"); err != nil {
			return nil, err
		}
		return &dictCompExpr{pos{t.line}, k, v, gens}, nil
	}
	d.keys, d.vals = []expr{k}, []expr{v}
	for p.isOp(",") {
		p.next()
		if p.isOp("}") {
			break
		}
		k, err := p.test()
		if err != nil {
			return nil, err
		}
		if _, err := p.expectOp(":"); err != nil {
			return nil, err
		}
		v, err := p.test()
		if err != nil {
			return nil, err
		}
		d.keys = append(d.keys, k)
		d.vals = append(d.vals, v)
	}
	if _, err := p.expectOp("}"); err != nil {
		return nil, err
	}
	return d, nil
}

// stringAtom joins adjacent string literals; any f-string part makes the result an
// f-string.
func (p *parser) stringAtom(t token) (expr, error) {
	strs := []token{t}
	for p.peek().kind == tString {
		strs = append(strs, p.next())
	}
	anyF := false
	for _, s := range strs {
		anyF = anyF || s.fstr
	}
	if !anyF {
		var b strings.Builder
		for _, s := range strs {
			b.WriteString(s.val)
		}
		return &constExpr{pos{t.line}, Str(b.String())}, nil
	}
	f := &fstrExpr{pos: pos{t.line}}
	for _, s := range strs {
		if !s.fstr {
			f.parts = append(f.parts, fstrPart{lit: s.val})
			continue
		}
		parts, err := parseFString(s.val, s.line)
		if err != nil {
			return nil, err
		}
		f.parts = append(f.parts, parts...)
	}
	return f, nil
}

func parseFString(body string, line int) ([]fstrPart, error) {
	var parts []fstrPart
	var lit strings.Builder
	ferr := func(msg string) error { return &Error{Type: "SyntaxError", Msg: "f-string: " + msg, Line: line} }
	i := 0
	for i < len(body) {
		c := body[i]
		if c == '{' && i+1 < len(body) && body[i+1] == '{' {
			lit.WriteByte('{')
			i += 2
			continue
		}
		if c == '}' {
			if i+1 < len(body) && body[i+1] == '}' {
				lit.WriteByte('}')
				i += 2
				continue
			}
			return nil, ferr("single '}' is not allowed")
		}
		if c != '{' {
			lit.WriteByte(c)
			i++
			continue
		}
		if lit.Len() > 0 {
			parts = append(parts, fstrPart{lit: lit.String()})
			lit.Reset()
		}
		// Find the end of the expression at depth 0.
		j := i + 1
		depth := 0
		var quote byte
		exprEnd, convAt, specAt := -1, -1, -1
	scan:
		for ; j < len(body); j++ {
			ch := body[j]
			if quote != 0 {
				if ch == quote {
					quote = 0
				}
				continue
			}
			switch ch {
			case '\'', '"':
				quote = ch
			case '(', '[', '{':
				depth++
			case ')', ']':
				depth--
			case '}':
				if depth == 0 {
					exprEnd = j
					break scan
				}
				depth--
			case '!':
				if depth == 0 && j+1 < len(body) && body[j+1] != '=' {
					convAt = j
					for k := j; k < len(body); k++ {
						if body[k] == ':' || body[k] == '}' {
							if body[k] == ':' {
								specAt = k
							}
							break
						}
					}
					for k := j; k < len(body); k++ {
						if body[k] == '}' {
							exprEnd = k
							break
						}
					}
					break scan
				}
			case ':':
				if depth == 0 {
					specAt = j
					for k := j; k < len(body); k++ {
						if body[k] == '{' {
							return nil, ferr("nested format specs are not supported")
						}
						if body[k] == '}' {
							exprEnd = k
							break
						}
					}
					break scan
				}
			}
		}
		if exprEnd < 0 {
			return nil, ferr("expecting '}'")
		}
		end := exprEnd
		if convAt >= 0 {
			end = convAt
		} else if specAt >= 0 {
			end = specAt
		}
		src := strings.TrimSpace(body[i+1 : end])
		if src == "" {
			return nil, ferr("empty expression")
		}
		if strings.HasSuffix(src, "=") && !strings.HasSuffix(src, "==") {
			return nil, ferr("the '=' specifier is not supported")
		}
		part := fstrPart{}
		if convAt >= 0 {
			stop := exprEnd
			if specAt > convAt {
				stop = specAt
			}
			conv := body[convAt+1 : stop]
			if conv != "r" && conv != "s" {
				return nil, ferr("conversion must be !r or !s")
			}
			part.conv = conv[0]
		}
		if specAt >= 0 {
			part.spec = body[specAt+1 : exprEnd]
		}
		// A triple-quoted f-string expression may span lines; it is one expression.
		toks, err := lex("(" + strings.ReplaceAll(src, "\n", " ") + ")")
		if err != nil {
			return nil, err
		}
		for k := range toks {
			toks[k].line = line
		}
		sub := &parser{toks: toks}
		e, err := sub.test()
		if err != nil {
			return nil, err
		}
		if sub.peek().kind != tNewline && sub.peek().kind != tEOF {
			return nil, ferr("invalid expression")
		}
		part.expr = e
		parts = append(parts, part)
		i = exprEnd + 1
	}
	if lit.Len() > 0 {
		parts = append(parts, fstrPart{lit: lit.String()})
	}
	return parts, nil
}

func parseNumber(s string) (Value, error) {
	s = strings.ReplaceAll(s, "_", "")
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		if len(s) > 2100 {
			return None, fmt.Errorf("too long")
		}
		i, ok := new(big.Int).SetString(s[2:], 16)
		if !ok {
			return None, fmt.Errorf("bad hex")
		}
		return Value{kind: KindInt, i: i}, nil
	}
	if len(s) > 2500 {
		// About 8300 bits: larger literals are refused before parsing.
		return None, fmt.Errorf("too long")
	}
	if !strings.ContainsAny(s, ".eE") {
		i, ok := new(big.Int).SetString(s, 10)
		if !ok {
			return None, fmt.Errorf("bad int")
		}
		return Value{kind: KindInt, i: i}, nil
	}
	if len(s) > 80 {
		return None, fmt.Errorf("too long")
	}
	// Bound the exponent before big.Rat expands it, so 1e999999999 cannot allocate.
	if k := strings.IndexAny(s, "eE"); k >= 0 {
		exp := strings.TrimLeft(s[k+1:], "+-")
		if len(exp) > 3 {
			return None, fmt.Errorf("exponent too large")
		}
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return None, fmt.Errorf("bad float")
	}
	// Bound exponents so 1e999999 cannot allocate a huge integer.
	if r.Num().BitLen() > 4096 || r.Denom().BitLen() > 4096 {
		return None, fmt.Errorf("too large")
	}
	return Value{kind: KindDecimal, d: r}, nil
}
