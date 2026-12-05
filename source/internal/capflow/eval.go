package capflow

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
)

func (in *Interp) eval(e expr) (Value, error) {
	if err := in.step(); err != nil {
		return None, err
	}
	switch x := e.(type) {
	case *constExpr:
		// A constExpr can also hold an already-evaluated value (augmented assignment);
		// it keeps its caps.
		return x.val.WithCaps(CodeCaps), nil
	case *nameExpr:
		if x.id == "..." {
			return None.WithCaps(CodeCaps), nil
		}
		return in.lookup(x.id, x.line())
	case *fstrExpr:
		return in.evalFString(x)
	case *listExpr:
		items, c, err := in.evalAll(x.elts)
		if err != nil {
			return None, err
		}
		return Value{kind: KindList, list: &listObj{items: items}, caps: c}, nil
	case *tupleExpr:
		items, c, err := in.evalAll(x.elts)
		if err != nil {
			return None, err
		}
		return Value{kind: KindTuple, list: &listObj{items: items}, caps: c}, nil
	case *dictExpr:
		d := newDict()
		c := CodeCaps
		for i := range x.keys {
			k, err := in.eval(x.keys[i])
			if err != nil {
				return None, err
			}
			if _, ok := hashKey(k); !ok {
				return None, errorf("TypeError", k.Caps(), "unhashable type: %s", k.TypeName())
			}
			v, err := in.eval(x.vals[i])
			if err != nil {
				return None, err
			}
			d.set(k, v)
			// Duplicate keys collapse, so the key set depends on the keys.
			c = c.Union(in.deep(k))
		}
		return Value{kind: KindDict, dict: d, caps: c}, nil
	case *listCompExpr:
		return in.evalListComp(x)
	case *dictCompExpr:
		return in.evalDictComp(x)
	case *unaryExpr:
		v, err := in.eval(x.x)
		if err != nil {
			return None, err
		}
		if x.op != "not" {
			in.mayRaise(v.Caps())
		}
		return in.unary(x.op, v)
	case *binExpr:
		l, err := in.eval(x.l)
		if err != nil {
			return None, err
		}
		r, err := in.eval(x.r)
		if err != nil {
			return None, err
		}
		in.mayRaise(l.Caps().Union(r.Caps()))
		return in.binop(x.op, l, r)
	case *boolExpr:
		// The result is one operand, chosen by the truth of earlier operands, and each
		// later operand runs only because of the earlier ones: both are control flow.
		var c Caps
		var v Value
		for i, ve := range x.vals {
			var err error
			v, err = in.withControlV(c, func() (Value, error) { return in.eval(ve) })
			if err != nil {
				return None, err
			}
			c = c.Union(v.Caps())
			if i == len(x.vals)-1 {
				break
			}
			if (x.op == "and") != v.Truthy() {
				break
			}
		}
		in.taintExprs(c, cacheKey{siteBool, x}, x.vals[1:]...)
		for _, ve := range x.vals[1:] {
			if exprMayFail(ve) {
				// In a run that evaluates more operands, one of them may fail.
				in.mayRaise(c)
				break
			}
		}
		return v.WithCaps(c.AsControl()), nil
	case *compareExpr:
		l, err := in.eval(x.l)
		if err != nil {
			return None, err
		}
		// Equality and order look inside containers, so the result depends on every
		// element.
		c := in.deep(l)
		result := true
		for i, op := range x.ops {
			var r Value
			var err error
			if i == 0 {
				r, err = in.eval(x.rights[i])
			} else {
				// This operand runs only because the earlier comparisons held.
				r, err = in.withControlV(c, func() (Value, error) { return in.eval(x.rights[i]) })
			}
			if err != nil {
				return None, err
			}
			c = c.Union(in.deep(r))
			if op != "==" && op != "!=" && op != "is" && op != "is not" {
				// Ordering and membership fail on some operand types.
				in.mayRaise(in.deep(l).Union(in.deep(r)))
			}
			ok, err := in.compare(op, l, r)
			if err != nil {
				return None, err
			}
			if !ok {
				result = false
				break
			}
			l = r
		}
		if len(x.rights) > 1 {
			in.taintExprs(c, cacheKey{siteCompare, x}, x.rights[1:]...)
			for _, re := range x.rights[1:] {
				if exprMayFail(re) {
					in.mayRaise(c)
					break
				}
			}
		}
		return Bool(result).WithCaps(c), nil
	case *ifExpr:
		t, err := in.eval(x.test)
		if err != nil {
			return None, err
		}
		branch := x.orelse
		if t.Truthy() {
			branch = x.body
		}
		v, err := in.withControlV(t.Caps(), func() (Value, error) { return in.eval(branch) })
		if err != nil {
			return None, err
		}
		in.taintExprs(t.Caps(), cacheKey{siteIfExpr, x}, x.body, x.orelse)
		if exprMayFail(x.body) || exprMayFail(x.orelse) {
			in.mayRaise(t.Caps())
		}
		return v.WithCaps(t.Caps().AsControl()), nil
	case *attrExpr:
		v, err := in.eval(x.x)
		if err != nil {
			return None, err
		}
		in.mayRaise(v.Caps())
		return in.attr(v, x.name)
	case *indexExpr:
		v, err := in.eval(x.x)
		if err != nil {
			return None, err
		}
		if s, ok := x.index.(*sliceExpr); ok {
			in.mayRaise(v.Caps())
			return in.slice(v, s)
		}
		idx, err := in.eval(x.index)
		if err != nil {
			return None, err
		}
		in.mayRaise(v.Caps().Union(in.deep(idx)))
		return in.index(v, idx)
	case *callExpr:
		return in.evalCall(x)
	case *sliceExpr:
		return None, errorf("SyntaxError", Caps{}, "slice outside of []")
	}
	return None, errorf("SyntaxError", Caps{}, "unsupported expression")
}

func (in *Interp) evalAll(es []expr) ([]Value, Caps, error) {
	items := make([]Value, 0, len(es))
	for _, e := range es {
		v, err := in.eval(e)
		if err != nil {
			return nil, Caps{}, err
		}
		items = append(items, v)
	}
	return items, CodeCaps, nil
}

// comprehension runs gens and calls body for each binding. The returned caps hold
// everything that decided which elements exist: iterables and filter conditions. Each
// binding, its filters and its body run in a control context that holds them.
func (in *Interp) comprehension(whole expr, gens []compFor, body func() error) (Caps, error) {
	in.scopes = append(in.scopes, map[string]Value{})
	defer func() { in.scopes = in.scopes[:len(in.scopes)-1] }()
	var shape Caps
	var rec func(i int) error
	rec = func(i int) error {
		if i == len(gens) {
			return body()
		}
		g := gens[i]
		iv, err := in.eval(g.iter)
		if err != nil {
			return err
		}
		in.mayRaise(iv.Caps())
		items, err := in.iterate(iv)
		if err != nil {
			return err
		}
		shape = shape.Union(iv.Caps())
		for _, it := range items {
			if err := in.step(); err != nil {
				return err
			}
			_, err := in.withControl(iv.Caps(), func() (flow, error) {
				if err := in.assign(g.target, it.WithCaps(iv.Caps().AsControl())); err != nil {
					return flowNormal, err
				}
				for _, ce := range g.ifs {
					cv, err := in.eval(ce)
					if err != nil {
						return flowNormal, err
					}
					shape = shape.Union(cv.Caps())
					in.addControl(cv.Caps())
					if !cv.Truthy() {
						return flowNormal, nil
					}
				}
				return flowNormal, rec(i + 1)
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
	err := rec(0)
	if err == nil {
		in.taintExprs(shape, cacheKey{siteComp, whole}, whole)
		// How many elements are built, and so whether one of them fails, depends on
		// the iterables and filters.
		in.mayRaise(shape)
	}
	return shape, err
}

func (in *Interp) evalListComp(x *listCompExpr) (Value, error) {
	var items []Value
	shape, err := in.comprehension(x, x.gens, func() error {
		v, err := in.eval(x.elt)
		if err != nil {
			return err
		}
		if err := in.checkSize(len(items) + 1); err != nil {
			return err
		}
		items = append(items, v)
		return nil
	})
	if err != nil {
		return None, err
	}
	return Value{kind: KindList, list: &listObj{items: items, caps: shape.AsControl()}, caps: CodeCaps}, nil
}

func (in *Interp) evalDictComp(x *dictCompExpr) (Value, error) {
	d := newDict()
	var keyCaps Caps
	shape, err := in.comprehension(x, x.gens, func() error {
		k, err := in.eval(x.key)
		if err != nil {
			return err
		}
		if _, ok := hashKey(k); !ok {
			return errorf("TypeError", k.Caps(), "unhashable type: %s", k.TypeName())
		}
		v, err := in.eval(x.val)
		if err != nil {
			return err
		}
		if err := in.checkSize(len(d.order) + 1); err != nil {
			return err
		}
		d.set(k, v)
		keyCaps = keyCaps.Union(in.deep(k))
		return nil
	})
	if err != nil {
		return None, err
	}
	d.caps = shape.AsControl().Union(keyCaps)
	return Value{kind: KindDict, dict: d, caps: CodeCaps}, nil
}

func (in *Interp) evalFString(x *fstrExpr) (Value, error) {
	var b strings.Builder
	c := CodeCaps
	for _, p := range x.parts {
		if p.expr == nil {
			b.WriteString(p.lit)
			continue
		}
		v, err := in.eval(p.expr)
		if err != nil {
			return None, err
		}
		c = c.Union(in.deep(v))
		if p.spec != "" {
			in.mayRaise(v.Caps())
		}
		if p.conv == 'r' {
			r, ok := v.reprLimited(maxStrBytes)
			if !ok {
				return None, errorf("LimitError", c, "string is too long")
			}
			v = Str(r)
		}
		s, ferr := formatValue(v, p.spec)
		if ferr != nil {
			return None, ferr.withCaps(v.Caps())
		}
		b.WriteString(s)
		in.chargeBytes(len(s))
		if b.Len() > maxStrBytes {
			return None, errorf("LimitError", c, "string is too long")
		}
	}
	return Str(b.String()).WithCaps(c), nil
}

// iterate returns the elements of an iterable. Each element keeps its own caps; the
// caller adds the container's caps where the shape matters.
func (in *Interp) iterate(v Value) ([]Value, error) {
	switch v.kind {
	case KindList, KindTuple:
		in.charge(len(v.list.items))
		return append([]Value(nil), v.list.items...), nil
	case KindStr:
		in.charge(len(v.s))
		var out []Value
		for _, r := range v.s {
			out = append(out, Str(string(r)).WithCaps(v.caps))
		}
		return out, nil
	case KindDict:
		in.charge(len(v.dict.order))
		out := make([]Value, len(v.dict.order))
		for i, h := range v.dict.order {
			out[i] = v.dict.keys[h]
		}
		return out, nil
	}
	return nil, errorf("TypeError", v.Caps(), "'%s' object is not iterable", v.TypeName())
}

func (in *Interp) unary(op string, v Value) (Value, error) {
	c := v.Caps()
	switch op {
	case "not":
		return Bool(!v.Truthy()).WithCaps(c), nil
	case "-":
		switch v.kind {
		case KindInt:
			return Value{kind: KindInt, i: new(big.Int).Neg(v.i), caps: c}, nil
		case KindBool:
			return Value{kind: KindInt, i: big.NewInt(-boolInt(v.b)), caps: c}, nil
		case KindDecimal:
			return Value{kind: KindDecimal, d: new(big.Rat).Neg(v.d), caps: c}, nil
		}
	case "+":
		switch v.kind {
		case KindInt, KindDecimal:
			return v, nil
		case KindBool:
			return Value{kind: KindInt, i: big.NewInt(boolInt(v.b)), caps: c}, nil
		}
	}
	return None, errorf("TypeError", c, "bad operand type for unary %s: '%s'", op, v.TypeName())
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// numeric returns v as an int or a rational, treating bool as int.
func numeric(v Value) (*big.Int, *big.Rat, bool) {
	switch v.kind {
	case KindBool:
		return big.NewInt(boolInt(v.b)), nil, true
	case KindInt:
		return v.i, nil, true
	case KindDecimal:
		return nil, v.d, true
	}
	return nil, nil, false
}

func toRat(i *big.Int, r *big.Rat) *big.Rat {
	if r != nil {
		return r
	}
	return new(big.Rat).SetInt(i)
}

func (in *Interp) intResult(i *big.Int, c Caps) (Value, error) {
	if i.BitLen() > maxIntBits {
		return None, errorf("LimitError", c, "integer is too large")
	}
	return Value{kind: KindInt, i: i, caps: c}, nil
}

func (in *Interp) ratResult(r *big.Rat, c Caps) (Value, error) {
	if r.Num().BitLen() > maxIntBits || r.Denom().BitLen() > maxIntBits {
		return None, errorf("LimitError", c, "number is too large")
	}
	return Value{kind: KindDecimal, d: r, caps: c}, nil
}

func (in *Interp) binop(op string, l, r Value) (Value, error) {
	c := l.Caps().Union(r.Caps())
	li, lr, lnum := numeric(l)
	ri, rr, rnum := numeric(r)
	if lnum && rnum {
		bothInt := lr == nil && rr == nil
		switch op {
		case "+", "-", "*":
			if bothInt {
				z := new(big.Int)
				switch op {
				case "+":
					z.Add(li, ri)
				case "-":
					z.Sub(li, ri)
				case "*":
					z.Mul(li, ri)
				}
				return in.intResult(z, c)
			}
			a, b := toRat(li, lr), toRat(ri, rr)
			z := new(big.Rat)
			switch op {
			case "+":
				z.Add(a, b)
			case "-":
				z.Sub(a, b)
			case "*":
				z.Mul(a, b)
			}
			return in.ratResult(z, c)
		case "/":
			b := toRat(ri, rr)
			if b.Sign() == 0 {
				return None, errorf("ZeroDivisionError", c, "division by zero")
			}
			return in.ratResult(new(big.Rat).Quo(toRat(li, lr), b), c)
		case "//", "%":
			if bothInt {
				if ri.Sign() == 0 {
					return None, errorf("ZeroDivisionError", c, "integer division or modulo by zero")
				}
				q, m := floorDivMod(li, ri)
				if op == "//" {
					return in.intResult(q, c)
				}
				return in.intResult(m, c)
			}
			a, b := toRat(li, lr), toRat(ri, rr)
			if b.Sign() == 0 {
				return None, errorf("ZeroDivisionError", c, "float division by zero")
			}
			// floor(a/b) and a - b*floor(a/b), as in Python.
			qr := new(big.Rat).Quo(a, b)
			fl := ratFloor(qr)
			if op == "//" {
				return in.ratResult(new(big.Rat).SetInt(fl), c)
			}
			return in.ratResult(new(big.Rat).Sub(a, new(big.Rat).Mul(b, new(big.Rat).SetInt(fl))), c)
		case "**":
			e := ri
			if rr != nil {
				if !rr.IsInt() {
					return None, errorf("ValueError", c, "fractional powers are not supported")
				}
				e = rr.Num()
			}
			if e.BitLen() > 16 || e.Int64() > 4096 || e.Int64() < -4096 {
				return None, errorf("LimitError", c, "exponent is too large")
			}
			n := e.Int64()
			// Bound the result size before computing it.
			b0 := toRat(li, lr)
			bits := int64(max(b0.Num().BitLen(), b0.Denom().BitLen()))
			if bits > 1 && bits*abs64(n) > maxIntBits {
				return None, errorf("LimitError", c, "number is too large")
			}
			if bothInt && n >= 0 {
				return in.intResult(new(big.Int).Exp(li, big.NewInt(n), nil), c)
			}
			base := toRat(li, lr)
			if n < 0 {
				if base.Sign() == 0 {
					return None, errorf("ZeroDivisionError", c, "zero to a negative power")
				}
				base = new(big.Rat).Inv(base)
				n = -n
			}
			num := new(big.Int).Exp(base.Num(), big.NewInt(n), nil)
			den := new(big.Int).Exp(base.Denom(), big.NewInt(n), nil)
			if num.BitLen() > maxIntBits || den.BitLen() > maxIntBits {
				return None, errorf("LimitError", c, "number is too large")
			}
			return in.ratResult(new(big.Rat).SetFrac(num, den), c)
		case "|", "&", "^":
			if !bothInt {
				return None, errorf("TypeError", c, "unsupported operand type(s) for %s: 'float'", op)
			}
			z := new(big.Int)
			switch op {
			case "|":
				z.Or(li, ri)
			case "&":
				z.And(li, ri)
			case "^":
				z.Xor(li, ri)
			}
			return in.intResult(z, c)
		}
	}
	switch op {
	case "+":
		switch {
		case l.kind == KindStr && r.kind == KindStr:
			if len(l.s)+len(r.s) > maxStrBytes {
				return None, errorf("LimitError", c, "string is too long")
			}
			in.chargeBytes(len(l.s) + len(r.s))
			return Str(l.s + r.s).WithCaps(c), nil
		case l.kind == KindList && r.kind == KindList, l.kind == KindTuple && r.kind == KindTuple:
			if err := in.checkSize(len(l.list.items) + len(r.list.items)); err != nil {
				return None, err
			}
			in.charge(len(l.list.items) + len(r.list.items))
			items := append(append([]Value(nil), l.list.items...), r.list.items...)
			return Value{kind: l.kind, list: &listObj{items: items}, caps: c}, nil
		}
	case "*":
		seq, n := l, r
		if !(n.kind == KindInt || n.kind == KindBool) {
			seq, n = r, l
		}
		if ni, _, ok := numeric(n); ok && (n.kind == KindInt || n.kind == KindBool) {
			count := ni.Int64()
			if !ni.IsInt64() || count < 0 {
				count = 0
			}
			switch seq.kind {
			case KindStr:
				if len(seq.s) > 0 && count > maxStrBytes/int64(len(seq.s)) {
					return None, errorf("LimitError", c, "string is too long")
				}
				in.chargeBytes(len(seq.s) * int(count))
				return Str(strings.Repeat(seq.s, int(count))).WithCaps(c), nil
			case KindList, KindTuple:
				if len(seq.list.items) == 0 || count == 0 {
					return Value{kind: seq.kind, list: &listObj{}, caps: c}, nil
				}
				if count > maxCollection/int64(len(seq.list.items)) {
					return None, errorf("LimitError", c, "collection is too large")
				}
				in.charge(len(seq.list.items) * int(count))
				items := make([]Value, 0, len(seq.list.items)*int(count))
				for i := int64(0); i < count; i++ {
					items = append(items, seq.list.items...)
				}
				return Value{kind: seq.kind, list: &listObj{items: items}, caps: c}, nil
			}
		}
	case "%":
		if l.kind == KindStr {
			return None, errorf("TypeError", c, "%%-formatting is not supported; use f-strings")
		}
	case "|":
		if l.kind == KindDict && r.kind == KindDict {
			if err := in.checkSize(len(l.dict.order) + len(r.dict.order)); err != nil {
				return None, err
			}
			in.charge(len(l.dict.order) + len(r.dict.order))
			d := newDict()
			for _, src := range []*dictObj{l.dict, r.dict} {
				for _, h := range src.order {
					d.set(src.keys[h], src.vals[h])
				}
			}
			return Value{kind: KindDict, dict: d, caps: c}, nil
		}
	}
	return None, errorf("TypeError", c, "unsupported operand type(s) for %s: '%s' and '%s'", op, l.TypeName(), r.TypeName())
}

func floorDivMod(a, b *big.Int) (*big.Int, *big.Int) {
	q, m := new(big.Int).QuoRem(a, b, new(big.Int))
	if m.Sign() != 0 && (m.Sign() < 0) != (b.Sign() < 0) {
		q.Sub(q, big.NewInt(1))
		m.Add(m, b)
	}
	return q, m
}

func ratFloor(r *big.Rat) *big.Int {
	q, m := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if m.Sign() < 0 {
		q.Sub(q, big.NewInt(1))
	}
	return q
}

// equal is Python ==.
func equal(a, b Value) bool { return equalB(a, b, &budget{}) }

func equalB(a, b Value, bg *budget) bool {
	bg.spend()
	if a.list != nil && a.list == b.list || a.dict != nil && a.dict == b.dict || a.rec != nil && a.rec == b.rec {
		return true
	}
	ai, ar, an := numeric(a)
	bi, br, bn := numeric(b)
	if an && bn {
		return toRat(ai, ar).Cmp(toRat(bi, br)) == 0
	}
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case KindNone:
		return true
	case KindStr:
		return a.s == b.s
	case KindList, KindTuple:
		if len(a.list.items) != len(b.list.items) {
			return false
		}
		for i := range a.list.items {
			if !equalB(a.list.items[i], b.list.items[i], bg) {
				return false
			}
		}
		return true
	case KindDict:
		if len(a.dict.order) != len(b.dict.order) {
			return false
		}
		for _, h := range a.dict.order {
			bv, ok := b.dict.vals[h]
			if !ok || !equalB(a.dict.vals[h], bv, bg) {
				return false
			}
		}
		return true
	case KindRecord:
		if a.rec.Class != b.rec.Class {
			return false
		}
		for _, f := range a.rec.Fields {
			if !equalB(a.rec.Vals[f], b.rec.Vals[f], bg) {
				return false
			}
		}
		return true
	case KindClass:
		return a.cls == b.cls
	case KindFunc:
		return a.fn == b.fn
	}
	return false
}

// order compares a and b for <, returning -1, 0 or 1.
func order(a, b Value) (int, bool) { return orderB(a, b, &budget{}) }

func orderB(a, b Value, bg *budget) (int, bool) {
	bg.spend()
	ai, ar, an := numeric(a)
	bi, br, bn := numeric(b)
	if an && bn {
		return toRat(ai, ar).Cmp(toRat(bi, br)), true
	}
	if a.kind == KindStr && b.kind == KindStr {
		return strings.Compare(a.s, b.s), true
	}
	if (a.kind == KindList || a.kind == KindTuple) && a.kind == b.kind {
		for i := 0; i < len(a.list.items) && i < len(b.list.items); i++ {
			if equalB(a.list.items[i], b.list.items[i], bg) {
				continue
			}
			return orderB(a.list.items[i], b.list.items[i], bg)
		}
		switch {
		case len(a.list.items) < len(b.list.items):
			return -1, true
		case len(a.list.items) > len(b.list.items):
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func (in *Interp) compare(op string, l, r Value) (bool, error) {
	c := in.deep(l).Union(in.deep(r))
	switch op {
	case "==":
		return in.eq(l, r), nil
	case "!=":
		return !in.eq(l, r), nil
	case "is", "is not":
		same := false
		switch {
		case l.kind == KindNone || r.kind == KindNone:
			same = l.kind == r.kind
		case l.kind == KindBool && r.kind == KindBool:
			same = l.b == r.b
		case l.list != nil && l.list == r.list, l.dict != nil && l.dict == r.dict, l.rec != nil && l.rec == r.rec:
			same = true
		default:
			same = in.eq(l, r) && l.kind == r.kind
		}
		return same == (op == "is"), nil
	case "in", "not in":
		var found bool
		switch r.kind {
		case KindStr:
			if l.kind != KindStr {
				return false, errorf("TypeError", c, "'in <string>' requires string as left operand, not %s", l.TypeName())
			}
			in.chargeBytes(len(r.s))
			found = strings.Contains(r.s, l.s)
		case KindList, KindTuple:
			for _, it := range r.list.items {
				if in.eq(l, it) {
					found = true
					break
				}
			}
		case KindDict:
			_, found = r.dict.get(l)
		default:
			return false, errorf("TypeError", c, "argument of type '%s' is not iterable", r.TypeName())
		}
		return found == (op == "in"), nil
	}
	cmp, ok := in.ord(l, r)
	if !ok {
		return false, errorf("TypeError", c, "'%s' not supported between instances of '%s' and '%s'", op, l.TypeName(), r.TypeName())
	}
	switch op {
	case "<":
		return cmp < 0, nil
	case "<=":
		return cmp <= 0, nil
	case ">":
		return cmp > 0, nil
	case ">=":
		return cmp >= 0, nil
	}
	return false, errorf("SyntaxError", Caps{}, "unknown comparison %s", op)
}

func (in *Interp) listIndex(v, idx Value) (int, error) {
	c := v.Caps().Union(in.deep(idx))
	ii, _, ok := numeric(idx)
	if !ok || idx.kind == KindDecimal {
		return 0, errorf("TypeError", c, "indices must be integers, not %s", idx.TypeName())
	}
	var n int
	switch v.kind {
	case KindStr:
		n = len([]rune(v.s))
	case KindList, KindTuple:
		n = len(v.list.items)
	default:
		return 0, errorf("TypeError", c, "'%s' object is not subscriptable", v.TypeName())
	}
	if !ii.IsInt64() {
		return 0, errorf("IndexError", c, "index out of range")
	}
	i := ii.Int64()
	if i < 0 {
		i += int64(n)
	}
	if i < 0 || i >= int64(n) {
		return 0, errorf("IndexError", c, "index out of range")
	}
	return int(i), nil
}

func (in *Interp) index(v, idx Value) (Value, error) {
	c := v.Caps().Union(in.deep(idx))
	switch v.kind {
	case KindList, KindTuple:
		i, err := in.listIndex(v, idx)
		if err != nil {
			return None, err
		}
		return v.list.items[i].WithCaps(c), nil
	case KindStr:
		in.chargeBytes(2 * len(v.s))
		rs := []rune(v.s)
		tmp := Value{kind: KindStr, s: v.s, caps: v.caps}
		i, err := in.listIndex(tmp, idx)
		if err != nil {
			return None, err
		}
		return Str(string(rs[i])).WithCaps(c), nil
	case KindDict:
		if _, ok := hashKey(idx); !ok {
			return None, errorf("TypeError", c, "unhashable type: %s", idx.TypeName())
		}
		got, ok := v.dict.get(idx)
		if !ok {
			return None, errorf("KeyError", c, "%s", idx.Repr())
		}
		return got.WithCaps(c), nil
	case KindRecord:
		if idx.kind == KindStr {
			if f, ok := v.rec.Vals[idx.s]; ok {
				return f.WithCaps(c), nil
			}
		}
		return None, errorf("KeyError", c, "%s", idx.Repr())
	}
	return None, errorf("TypeError", c, "'%s' object is not subscriptable", v.TypeName())
}

func (in *Interp) slice(v Value, s *sliceExpr) (Value, error) {
	c := v.Caps()
	bound := func(e expr) (*int64, error) {
		if e == nil {
			return nil, nil
		}
		b, err := in.eval(e)
		if err != nil {
			return nil, err
		}
		c = c.Union(b.Caps())
		in.mayRaise(b.Caps())
		if b.kind == KindNone {
			return nil, nil
		}
		bi, _, ok := numeric(b)
		if !ok || b.kind == KindDecimal || !bi.IsInt64() {
			return nil, errorf("TypeError", c, "slice indices must be integers")
		}
		x := bi.Int64()
		return &x, nil
	}
	lo, err := bound(s.lo)
	if err != nil {
		return None, err
	}
	hi, err := bound(s.hi)
	if err != nil {
		return None, err
	}
	st, err := bound(s.step)
	if err != nil {
		return None, err
	}
	var items []Value
	var runes []rune
	n := 0
	switch v.kind {
	case KindList, KindTuple:
		items = v.list.items
		n = len(items)
	case KindStr:
		in.chargeBytes(len(v.s))
		runes = []rune(v.s)
		n = len(runes)
	default:
		return None, errorf("TypeError", c, "'%s' object is not subscriptable", v.TypeName())
	}
	step := int64(1)
	if st != nil {
		step = *st
	}
	if step == 0 {
		return None, errorf("ValueError", c, "slice step cannot be zero")
	}
	norm := func(p *int64, def int64) int64 {
		if p == nil {
			return def
		}
		x := *p
		if x < 0 {
			x += int64(n)
		}
		if step > 0 {
			return min(max(x, 0), int64(n))
		}
		return min(max(x, -1), int64(n)-1)
	}
	var a, b int64
	if step > 0 {
		a, b = norm(lo, 0), norm(hi, int64(n))
	} else {
		a, b = norm(lo, int64(n)-1), norm(hi, -1)
	}
	in.charge(int(min(int64(n), max(b-a, a-b))))
	var idxs []int64
	for i := a; (step > 0 && i < b) || (step < 0 && i > b); {
		idxs = append(idxs, i)
		// Stop before i += step can overflow: the next index would be out of range.
		if (step > 0 && i > b-step) || (step < 0 && i < b-step) {
			break
		}
		i += step
	}
	if v.kind == KindStr {
		var sb strings.Builder
		for _, i := range idxs {
			sb.WriteRune(runes[i])
		}
		return Str(sb.String()).WithCaps(c), nil
	}
	out := make([]Value, len(idxs))
	for k, i := range idxs {
		out[k] = items[i]
	}
	return Value{kind: v.kind, list: &listObj{items: out}, caps: c}, nil
}

func (in *Interp) attr(v Value, name string) (Value, error) {
	if v.kind == KindRecord {
		if f, ok := v.rec.Vals[name]; ok {
			return f.WithCaps(v.caps), nil
		}
	}
	if m, ok := in.method(v, name); ok {
		return m, nil
	}
	return None, errorf("AttributeError", v.Caps(), "'%s' object has no attribute '%s'", v.TypeName(), name)
}

func (in *Interp) evalCall(x *callExpr) (Value, error) {
	fv, err := in.eval(x.fn)
	if err != nil {
		return None, err
	}
	args := make([]Value, 0, len(x.args))
	for _, a := range x.args {
		v, err := in.eval(a)
		if err != nil {
			return None, err
		}
		args = append(args, v)
	}
	kwargs := make([]kwarg, 0, len(x.kwargs))
	for _, k := range x.kwargs {
		v, err := in.eval(k.val)
		if err != nil {
			return None, err
		}
		kwargs = append(kwargs, kwarg{k.name, v})
	}
	fc := fv.Caps()
	switch {
	case fv.kind == KindFunc && fv.fn.tool == nil && safeBuiltins[fv.fn.name] && fv.fn.name == builtinName(fv) && len(kwargs) == 0:
		// These builtins fail only on limits, never on the value of their positional
		// arguments. Keyword arguments (print's sep and end) can be of a wrong type.
		in.mayRaise(fc)
	case fv.kind == KindFunc && fv.fn.bound:
		// A method reads its receiver, including the receiver's elements.
		in.mayRaise(fc.Union(in.deep(fv.fn.recv)).Union(in.argCaps(args, kwargs)))
	default:
		in.mayRaise(fc.Union(in.argCaps(args, kwargs)))
	}
	// Which function runs depends on how the function value was chosen: the call, its
	// effects and its result depend on that choice.
	v, err := in.withControlV(fc, func() (Value, error) {
		switch fv.kind {
		case KindFunc:
			if fv.fn.tool != nil {
				return in.callTool(fv.fn.tool, args, kwargs)
			}
			return fv.fn.call(in, args, kwargs)
		case KindClass:
			return in.construct(fv.cls, args, kwargs)
		}
		return None, errorf("TypeError", fc, "'%s' object is not callable", fv.TypeName())
	})
	if err != nil {
		var pe *Error
		if errors.As(err, &pe) {
			return None, pe.withCaps(fc.AsControl())
		}
		return None, err
	}
	return v.WithCaps(fc.AsControl()), nil
}

// safeBuiltins never fail because of the values of their arguments, only on limits.
var safeBuiltins = map[string]bool{"print": true, "str": true, "repr": true, "bool": true}

// builtinName returns the name a builtin value was created with, or "" for a bound
// method, so a method named like a builtin is not treated as safe.
func builtinName(fv Value) string {
	if fv.fn.bound {
		return ""
	}
	return fv.fn.name
}

type kwarg struct {
	name string
	val  Value
}

func (e *Error) withCaps(c Caps) *Error {
	e.Caps = e.Caps.Union(c)
	return e
}

var _ = fmt.Sprintf
