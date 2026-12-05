package capflow

// Expressions.

type expr interface{ line() int }

type pos struct{ ln int }

func (p pos) line() int { return p.ln }

type nameExpr struct {
	pos
	id string
}

type constExpr struct {
	pos
	val Value
}

type fstrPart struct {
	lit  string
	expr expr // nil for a literal part
	conv byte // 0, 'r' or 's'
	spec string
}

type fstrExpr struct {
	pos
	parts []fstrPart
}

type listExpr struct {
	pos
	elts []expr
}

type tupleExpr struct {
	pos
	elts []expr
}

type dictExpr struct {
	pos
	keys, vals []expr
}

type compFor struct {
	target expr
	iter   expr
	ifs    []expr
}

type listCompExpr struct {
	pos
	elt  expr
	gens []compFor
}

type dictCompExpr struct {
	pos
	key, val expr
	gens     []compFor
}

type binExpr struct {
	pos
	op   string
	l, r expr
}

type unaryExpr struct {
	pos
	op string // "-", "+", "not"
	x  expr
}

type boolExpr struct {
	pos
	op   string // "and" or "or"
	vals []expr
}

type compareExpr struct {
	pos
	l      expr
	ops    []string // "<", "in", "not in", "is", "is not", ...
	rights []expr
}

type ifExpr struct {
	pos
	test, body, orelse expr
}

type keyword struct {
	name string
	val  expr
}

type callExpr struct {
	pos
	fn     expr
	args   []expr
	kwargs []keyword
}

type attrExpr struct {
	pos
	x    expr
	name string
}

type sliceExpr struct {
	pos
	lo, hi, step expr // each may be nil
}

type indexExpr struct {
	pos
	x, index expr
}

// Statements.

type stmt interface{ line() int }

type assignStmt struct {
	pos
	targets []expr
	val     expr
}

type augAssignStmt struct {
	pos
	target expr
	op     string // "+", "-", ...
	val    expr
}

type exprStmt struct {
	pos
	x expr
}

type ifStmt struct {
	pos
	test   expr
	body   []stmt
	orelse []stmt
}

type forStmt struct {
	pos
	target expr
	iter   expr
	body   []stmt
	orelse []stmt
}

type whileStmt struct {
	pos
	test   expr
	body   []stmt
	orelse []stmt
}

type breakStmt struct{ pos }
type continueStmt struct{ pos }
type passStmt struct{ pos }

type classField struct {
	name  string
	annot expr
	desc  string // from a Field(description=...) default or a trailing docstring
}

type classStmt struct {
	pos
	name   string
	doc    string
	fields []classField
}

// importStmt is accepted only for names the program may use anyway (pydantic.BaseModel,
// typing names), and does nothing.
type importStmt struct{ pos }
