package capflow

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// callable is a builtin function, a bound method or a tool.
type callable struct {
	name  string
	tool  *Tool
	bound bool  // a method bound to a receiver
	recv  Value // the receiver of a bound method
	fn    func(in *Interp, args []Value, kw []kwarg) (Value, error)
}

func (c *callable) call(in *Interp, args []Value, kw []kwarg) (Value, error) {
	return c.fn(in, args, kw)
}

func fnValue(name string, f func(in *Interp, args []Value, kw []kwarg) (Value, error)) Value {
	return Value{kind: KindFunc, fn: &callable{name: name, fn: f}, caps: CodeCaps}
}

// argCaps is the union of the caps of all arguments, deep.
func (in *Interp) argCaps(args []Value, kw []kwarg) Caps {
	var c Caps
	for _, a := range args {
		c = c.Union(in.deep(a))
	}
	for _, k := range kw {
		c = c.Union(in.deep(k.val))
	}
	return c
}

func shallowCaps(args []Value) Caps {
	var c Caps
	for _, a := range args {
		c = c.Union(a.Caps())
	}
	return c
}

func noKw(name string, kw []kwarg) error {
	if len(kw) > 0 {
		return errorf("TypeError", Caps{}, "%s() takes no keyword arguments", name)
	}
	return nil
}

func nargs(name string, args []Value, lo, hi int) error {
	if len(args) < lo || len(args) > hi {
		if lo == hi {
			return errorf("TypeError", Caps{}, "%s() takes %d argument(s), got %d", name, lo, len(args))
		}
		return errorf("TypeError", Caps{}, "%s() takes %d to %d arguments, got %d", name, lo, hi, len(args))
	}
	return nil
}

func kwLookup(kw []kwarg, name string) (Value, bool) {
	for _, k := range kw {
		if k.name == name {
			return k.val, true
		}
	}
	return None, false
}

func onlyKw(fname string, kw []kwarg, allowed ...string) error {
	for _, k := range kw {
		ok := false
		for _, a := range allowed {
			if k.name == a {
				ok = true
			}
		}
		if !ok {
			return errorf("TypeError", Caps{}, "%s() got an unexpected keyword argument '%s'", fname, k.name)
		}
	}
	return nil
}

// typeNames are the type names usable in annotations and as conversion functions.
var annotationNames = map[string]TypeKind{
	"str": TStr, "int": TInt, "float": TFloat, "Decimal": TFloat, "bool": TBool,
	"Address": TAddress, "Any": TAny, "None": TNone,
}

func (in *Interp) makeBuiltins() map[string]Value {
	b := map[string]Value{}
	b["print"] = fnValue("print", biPrint)
	b["len"] = fnValue("len", biLen)
	b["str"] = fnValue("str", biStr)
	b["repr"] = fnValue("repr", biRepr)
	b["int"] = fnValue("int", biInt)
	b["float"] = fnValue("float", biFloat)
	b["Decimal"] = fnValue("Decimal", biFloat)
	b["bool"] = fnValue("bool", biBool)
	b["list"] = fnValue("list", biList)
	b["tuple"] = fnValue("tuple", biTuple)
	b["dict"] = fnValue("dict", biDict)
	b["range"] = fnValue("range", biRange)
	b["enumerate"] = fnValue("enumerate", biEnumerate)
	b["zip"] = fnValue("zip", biZip)
	b["sorted"] = fnValue("sorted", biSorted)
	b["reversed"] = fnValue("reversed", biReversed)
	b["min"] = fnValue("min", func(in *Interp, a []Value, kw []kwarg) (Value, error) { return biMinMax(in, "min", a, kw, -1) })
	b["max"] = fnValue("max", func(in *Interp, a []Value, kw []kwarg) (Value, error) { return biMinMax(in, "max", a, kw, 1) })
	b["sum"] = fnValue("sum", biSum)
	b["abs"] = fnValue("abs", biAbs)
	b["round"] = fnValue("round", biRound)
	b["any"] = fnValue("any", func(in *Interp, a []Value, kw []kwarg) (Value, error) { return biAnyAll(in, "any", a, kw, true) })
	b["all"] = fnValue("all", func(in *Interp, a []Value, kw []kwarg) (Value, error) { return biAnyAll(in, "all", a, kw, false) })
	b["isinstance"] = fnValue("isinstance", biIsinstance)
	b["query_ai_assistant"] = fnValue("query_ai_assistant", biQuery)
	// Names that are only meaningful in class definitions and imports.
	for _, n := range []string{"BaseModel", "Field", "Optional", "List", "Dict", "Any", "Address"} {
		name := n
		b[n] = fnValue(n, func(*Interp, []Value, []kwarg) (Value, error) {
			return None, errorf("TypeError", Caps{}, "%s can only be used in a class definition", name)
		})
	}
	return b
}

func biPrint(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := onlyKw("print", kw, "sep", "end"); err != nil {
		return None, err
	}
	sep, end := " ", ""
	c := in.ctl
	if v, ok := kwLookup(kw, "sep"); ok {
		if v.kind != KindStr {
			return None, errorf("TypeError", v.Caps(), "sep must be a string")
		}
		sep = v.s
		c = c.Union(v.Caps())
	}
	if v, ok := kwLookup(kw, "end"); ok {
		c = c.Union(v.Caps())
		switch {
		case v.kind == KindNone:
		case v.kind != KindStr:
			return None, errorf("TypeError", v.Caps(), "end must be a string")
		case v.s != "\n":
			end = v.s
		}
	}
	parts := make([]string, len(args))
	total := len(end)
	for i, a := range args {
		c = c.Union(in.deep(a))
		p, ok := a.strLimited(maxStrBytes)
		if i > 0 {
			total += len(sep)
		}
		total += len(p)
		if !ok || total > maxStrBytes || in.outBytes+total > maxOutputBytes {
			return None, errorf("LimitError", c, "output is too long")
		}
		in.chargeBytes(len(p))
		parts[i] = p
	}
	text := strings.Join(parts, sep) + end
	in.outBytes += len(text)
	if len(text) > maxStrBytes || in.outBytes > maxOutputBytes {
		return None, errorf("LimitError", c, "output is too long")
	}
	in.chargeBytes(len(text))
	in.outputs = append(in.outputs, Output{Text: text, Caps: c})
	return None.WithCaps(CodeCaps), nil
}

func biLen(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := noKw("len", kw); err != nil {
		return None, err
	}
	if err := nargs("len", args, 1, 1); err != nil {
		return None, err
	}
	v := args[0]
	var n int
	switch v.kind {
	case KindStr:
		in.chargeBytes(len(v.s))
		n = utf8.RuneCountInString(v.s)
	case KindList, KindTuple:
		n = len(v.list.items)
	case KindDict:
		n = len(v.dict.order)
	default:
		return None, errorf("TypeError", v.Caps(), "object of type '%s' has no len()", v.TypeName())
	}
	return Int64(int64(n)).WithCaps(v.Caps()), nil
}

func biStr(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := noKw("str", kw); err != nil {
		return None, err
	}
	if err := nargs("str", args, 0, 1); err != nil {
		return None, err
	}
	if len(args) == 0 {
		return Str("").WithCaps(CodeCaps), nil
	}
	out, ok := args[0].strLimited(maxStrBytes)
	if !ok {
		return None, errorf("LimitError", in.deep(args[0]), "string is too long")
	}
	in.chargeBytes(len(out))
	return Str(out).WithCaps(in.deep(args[0])), nil
}

func biRepr(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := nargs("repr", args, 1, 1); err != nil {
		return None, err
	}
	out, ok := args[0].reprLimited(maxStrBytes)
	if !ok {
		return None, errorf("LimitError", in.deep(args[0]), "string is too long")
	}
	in.chargeBytes(len(out))
	return Str(out).WithCaps(in.deep(args[0])), nil
}

func biInt(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := onlyKw("int", kw, "base"); err != nil {
		return None, err
	}
	if err := nargs("int", args, 0, 2); err != nil {
		return None, err
	}
	if len(args) == 0 {
		return Int64(0).WithCaps(CodeCaps), nil
	}
	v := args[0]
	base := 10
	if bv, ok := kwLookup(kw, "base"); ok {
		args = append(args, bv)
	}
	c := shallowCaps(args)
	if len(args) == 2 {
		bi, _, ok := numeric(args[1])
		if !ok || !bi.IsInt64() || (bi.Int64() != 0 && (bi.Int64() < 2 || bi.Int64() > 36)) {
			return None, errorf("ValueError", c, "invalid base")
		}
		base = int(bi.Int64())
		if v.kind != KindStr {
			return None, errorf("TypeError", c, "int() can't convert non-string with explicit base")
		}
	}
	switch v.kind {
	case KindBool, KindInt:
		i, _, _ := numeric(v)
		return in.intResult(new(big.Int).Set(i), c)
	case KindDecimal:
		// Truncate toward zero.
		q := new(big.Int).Quo(v.d.Num(), v.d.Denom())
		return in.intResult(q, c)
	case KindStr:
		s := strings.TrimSpace(strings.ReplaceAll(v.s, "_", ""))
		if len(s) > 2000 {
			return None, errorf("ValueError", c, "string is too long for int()")
		}
		i, ok := new(big.Int).SetString(s, base)
		if !ok {
			return None, errorf("ValueError", c, "invalid literal for int() with base %d: %s", base, pyQuote(v.s))
		}
		return in.intResult(i, c)
	}
	return None, errorf("TypeError", c, "int() argument must be a string or a number, not '%s'", v.TypeName())
}

func biFloat(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := noKw("float", kw); err != nil {
		return None, err
	}
	if err := nargs("float", args, 0, 1); err != nil {
		return None, err
	}
	if len(args) == 0 {
		return Value{kind: KindDecimal, d: new(big.Rat), caps: CodeCaps}, nil
	}
	v := args[0]
	c := v.Caps()
	switch v.kind {
	case KindBool, KindInt, KindDecimal:
		i, r, _ := numeric(v)
		return in.ratResult(new(big.Rat).Set(toRat(i, r)), c)
	case KindStr:
		s := strings.TrimSpace(strings.ReplaceAll(v.s, ",", ""))
		n, err := parseNumber(s)
		if err != nil || s == "" || strings.HasPrefix(strings.ToLower(s), "0x") {
			return None, errorf("ValueError", c, "could not convert string to float: %s", pyQuote(v.s))
		}
		i, r, _ := numeric(n)
		return in.ratResult(new(big.Rat).Set(toRat(i, r)), c)
	}
	return None, errorf("TypeError", c, "float() argument must be a string or a number, not '%s'", v.TypeName())
}

func biBool(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := nargs("bool", args, 0, 1); err != nil {
		return None, err
	}
	if len(args) == 0 {
		return Bool(false).WithCaps(CodeCaps), nil
	}
	return Bool(args[0].Truthy()).WithCaps(args[0].Caps()), nil
}

func biList(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := nargs("list", args, 0, 1); err != nil {
		return None, err
	}
	if len(args) == 0 {
		return Value{kind: KindList, list: &listObj{}, caps: CodeCaps}, nil
	}
	items, err := in.iterate(args[0])
	if err != nil {
		return None, err
	}
	return Value{kind: KindList, list: &listObj{items: items, caps: args[0].Caps()}, caps: CodeCaps}, nil
}

func biTuple(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := nargs("tuple", args, 0, 1); err != nil {
		return None, err
	}
	if len(args) == 0 {
		return Value{kind: KindTuple, list: &listObj{}, caps: CodeCaps}, nil
	}
	items, err := in.iterate(args[0])
	if err != nil {
		return None, err
	}
	return Value{kind: KindTuple, list: &listObj{items: items}, caps: args[0].Caps()}, nil
}

func biDict(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := nargs("dict", args, 0, 1); err != nil {
		return None, err
	}
	d := newDict()
	c := CodeCaps
	if len(args) == 1 {
		src := args[0]
		c = c.Union(src.Caps())
		switch src.kind {
		case KindDict:
			in.charge(len(src.dict.order))
			for _, h := range src.dict.order {
				d.set(src.dict.keys[h], src.dict.vals[h])
			}
		case KindRecord:
			for _, f := range src.rec.Fields {
				d.set(Str(f), src.rec.Vals[f])
			}
		default:
			pairs, err := in.iterate(src)
			if err != nil {
				return None, err
			}
			for _, p := range pairs {
				kv, err := in.iterate(p)
				if err != nil || len(kv) != 2 {
					return None, errorf("ValueError", p.Caps(), "dictionary update sequence element has wrong length")
				}
				if _, ok := hashKey(kv[0]); !ok {
					return None, errorf("TypeError", kv[0].Caps(), "unhashable type: %s", kv[0].TypeName())
				}
				d.set(kv[0], kv[1])
				c = c.Union(in.deep(kv[0])).Union(p.Caps())
			}
		}
	}
	in.charge(len(kw))
	for _, k := range kw {
		d.set(Str(k.name).WithCaps(CodeCaps), k.val)
	}
	d.caps = c
	return Value{kind: KindDict, dict: d, caps: CodeCaps}, nil
}

func biRange(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := noKw("range", kw); err != nil {
		return None, err
	}
	if err := nargs("range", args, 1, 3); err != nil {
		return None, err
	}
	c := shallowCaps(args)
	nums := make([]int64, len(args))
	for i, a := range args {
		ai, _, ok := numeric(a)
		if !ok || a.kind == KindDecimal || !ai.IsInt64() {
			return None, errorf("TypeError", c, "range() arguments must be integers")
		}
		nums[i] = ai.Int64()
	}
	start, stop, step := int64(0), int64(0), int64(1)
	switch len(nums) {
	case 1:
		stop = nums[0]
	case 2:
		start, stop = nums[0], nums[1]
	case 3:
		start, stop, step = nums[0], nums[1], nums[2]
	}
	if step == 0 {
		return None, errorf("ValueError", c, "range() arg 3 must not be zero")
	}
	var items []Value
	for i := start; (step > 0 && i < stop) || (step < 0 && i > stop); {
		if len(items) >= maxCollection {
			return None, errorf("LimitError", c, "range is too large")
		}
		items = append(items, Int64(i))
		if (step > 0 && i > stop-step) || (step < 0 && i < stop-step) {
			break
		}
		i += step
	}
	in.charge(len(items))
	return Value{kind: KindList, list: &listObj{items: items, caps: c}, caps: CodeCaps}, nil
}

func biEnumerate(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := onlyKw("enumerate", kw, "start"); err != nil {
		return None, err
	}
	if err := nargs("enumerate", args, 1, 2); err != nil {
		return None, err
	}
	start := big.NewInt(0)
	sc := Caps{}
	if v, ok := kwLookup(kw, "start"); ok {
		args = append(args, v)
	}
	if len(args) == 2 {
		si, _, ok := numeric(args[1])
		if !ok || args[1].kind == KindDecimal {
			return None, errorf("TypeError", args[1].Caps(), "start must be an integer")
		}
		start = si
		sc = args[1].Caps()
	}
	items, err := in.iterate(args[0])
	if err != nil {
		return None, err
	}
	out := make([]Value, len(items))
	for i, it := range items {
		n := new(big.Int).Add(start, big.NewInt(int64(i)))
		out[i] = Value{kind: KindTuple, list: &listObj{items: []Value{Int(n).WithCaps(sc.Union(args[0].Caps())), it}}, caps: CodeCaps}
	}
	return Value{kind: KindList, list: &listObj{items: out, caps: args[0].Caps()}, caps: CodeCaps}, nil
}

func biZip(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := noKw("zip", kw); err != nil {
		return None, err
	}
	var lists [][]Value
	shape := Caps{}
	n := -1
	for _, a := range args {
		items, err := in.iterate(a)
		if err != nil {
			return None, err
		}
		lists = append(lists, items)
		shape = shape.Union(a.Caps())
		if n < 0 || len(items) < n {
			n = len(items)
		}
	}
	if n < 0 {
		n = 0
	}
	out := make([]Value, n)
	for i := 0; i < n; i++ {
		row := make([]Value, len(lists))
		for j := range lists {
			row[j] = lists[j][i]
		}
		out[i] = Value{kind: KindTuple, list: &listObj{items: row}, caps: CodeCaps}
	}
	return Value{kind: KindList, list: &listObj{items: out, caps: shape}, caps: CodeCaps}, nil
}

// sortValues sorts items in place. The order depends on every element, so the result
// carries their caps.
func (in *Interp) sortValues(items []Value, reverse bool) (Caps, error) {
	var c Caps
	var sortErr error
	for _, it := range items {
		c = c.Union(in.deep(it))
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if reverse {
			a, b = b, a
		}
		cmp, ok := in.ord(a, b)
		if !ok && sortErr == nil {
			sortErr = errorf("TypeError", c, "'<' not supported between instances of '%s' and '%s'", a.TypeName(), b.TypeName())
		}
		return cmp < 0
	})
	return c, sortErr
}

func biSorted(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := onlyKw("sorted", kw, "reverse"); err != nil {
		return None, err
	}
	if err := nargs("sorted", args, 1, 1); err != nil {
		return None, err
	}
	reverse := false
	var rc Caps
	if v, ok := kwLookup(kw, "reverse"); ok {
		reverse = v.Truthy()
		rc = v.Caps()
	}
	items, err := in.iterate(args[0])
	if err != nil {
		return None, err
	}
	c, err := in.sortValues(items, reverse)
	if err != nil {
		return None, err
	}
	return Value{kind: KindList, list: &listObj{items: items, caps: c.Union(rc).Union(args[0].Caps())}, caps: CodeCaps}, nil
}

func biReversed(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := nargs("reversed", args, 1, 1); err != nil {
		return None, err
	}
	items, err := in.iterate(args[0])
	if err != nil {
		return None, err
	}
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	return Value{kind: KindList, list: &listObj{items: items, caps: args[0].Caps()}, caps: CodeCaps}, nil
}

func biMinMax(in *Interp, name string, args []Value, kw []kwarg, sign int) (Value, error) {
	if err := onlyKw(name, kw, "default"); err != nil {
		return None, err
	}
	items := args
	c := Caps{}
	if len(args) == 1 {
		var err error
		items, err = in.iterate(args[0])
		if err != nil {
			return None, err
		}
		c = args[0].Caps()
	}
	if len(items) == 0 {
		if d, ok := kwLookup(kw, "default"); ok {
			return d.WithCaps(c.AsControl()), nil
		}
		return None, errorf("ValueError", c, "%s() arg is an empty sequence", name)
	}
	best := items[0]
	c = c.Union(in.deep(best))
	for _, it := range items[1:] {
		c = c.Union(in.deep(it))
		cmp, ok := in.ord(it, best)
		if !ok {
			return None, errorf("TypeError", c, "'<' not supported between instances of '%s' and '%s'", it.TypeName(), best.TypeName())
		}
		if cmp*sign > 0 {
			best = it
		}
	}
	// Which element wins depends on all of them.
	return best.WithCaps(c.AsControl()), nil
}

func biSum(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := onlyKw("sum", kw, "start"); err != nil {
		return None, err
	}
	if v, ok := kwLookup(kw, "start"); ok {
		args = append(args, v)
	}
	if err := nargs("sum", args, 1, 2); err != nil {
		return None, err
	}
	acc := Int64(0).WithCaps(CodeCaps)
	if len(args) == 2 {
		acc = args[1]
	}
	items, err := in.iterate(args[0])
	if err != nil {
		return None, err
	}
	acc = acc.WithCaps(args[0].Caps())
	for _, it := range items {
		if it.kind == KindStr {
			return None, errorf("TypeError", it.Caps(), "sum() can't sum strings; use ''.join(seq)")
		}
		if acc, err = in.binop("+", acc, it); err != nil {
			return None, err
		}
	}
	return acc, nil
}

func biAbs(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := nargs("abs", args, 1, 1); err != nil {
		return None, err
	}
	v := args[0]
	i, r, ok := numeric(v)
	if !ok {
		return None, errorf("TypeError", v.Caps(), "bad operand type for abs(): '%s'", v.TypeName())
	}
	if r != nil {
		return Value{kind: KindDecimal, d: new(big.Rat).Abs(r), caps: v.Caps()}, nil
	}
	return Value{kind: KindInt, i: new(big.Int).Abs(i), caps: v.Caps()}, nil
}

// biRound rounds half to even, as Python 3 does.
func biRound(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := onlyKw("round", kw, "ndigits"); err != nil {
		return None, err
	}
	if v, ok := kwLookup(kw, "ndigits"); ok {
		args = append(args, v)
	}
	if err := nargs("round", args, 1, 2); err != nil {
		return None, err
	}
	c := shallowCaps(args)
	i, r, ok := numeric(args[0])
	if !ok {
		return None, errorf("TypeError", c, "type %s doesn't define __round__", args[0].TypeName())
	}
	nd := int64(0)
	hasND := len(args) == 2 && args[1].kind != KindNone
	if hasND {
		ni, _, ok := numeric(args[1])
		if !ok || args[1].kind == KindDecimal || !ni.IsInt64() || ni.Int64() > 100 || ni.Int64() < -100 {
			return None, errorf("TypeError", c, "ndigits must be a small integer")
		}
		nd = ni.Int64()
	}
	x := toRat(i, r)
	scale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(abs64(nd)), nil))
	y := new(big.Rat).Set(x)
	if nd >= 0 {
		y.Mul(y, scale)
	} else {
		y.Quo(y, scale)
	}
	n := roundHalfEven(y)
	out := new(big.Rat).SetInt(n)
	if nd >= 0 {
		out.Quo(out, scale)
	} else {
		out.Mul(out, scale)
	}
	if !hasND || (r == nil && args[0].kind != KindDecimal) {
		if out.IsInt() {
			return in.intResult(new(big.Int).Set(out.Num()), c)
		}
	}
	return in.ratResult(out, c)
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

func roundHalfEven(x *big.Rat) *big.Int {
	fl := ratFloor(x)
	frac := new(big.Rat).Sub(x, new(big.Rat).SetInt(fl))
	switch frac.Cmp(big.NewRat(1, 2)) {
	case 1:
		return fl.Add(fl, big.NewInt(1))
	case 0:
		if fl.Bit(0) == 1 {
			return fl.Add(fl, big.NewInt(1))
		}
	}
	return fl
}

func biAnyAll(in *Interp, name string, args []Value, kw []kwarg, isAny bool) (Value, error) {
	if err := nargs(name, args, 1, 1); err != nil {
		return None, err
	}
	items, err := in.iterate(args[0])
	if err != nil {
		return None, err
	}
	c := args[0].Caps()
	for _, it := range items {
		c = c.Union(it.Caps())
		if it.Truthy() == isAny {
			return Bool(isAny).WithCaps(c), nil
		}
	}
	return Bool(!isAny).WithCaps(c), nil
}

func biIsinstance(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := nargs("isinstance", args, 2, 2); err != nil {
		return None, err
	}
	v, t := args[0], args[1]
	c := v.Caps().Union(in.deep(t))
	var check func(t Value) (bool, error)
	check = func(t Value) (bool, error) {
		switch t.kind {
		case KindClass:
			return v.kind == KindRecord && v.rec.Class == t.cls, nil
		case KindTuple:
			for _, x := range t.list.items {
				ok, err := check(x)
				if err != nil || ok {
					return ok, err
				}
			}
			return false, nil
		case KindFunc:
			switch t.fn.name {
			case "str":
				return v.kind == KindStr, nil
			case "int":
				return v.kind == KindInt || v.kind == KindBool, nil
			case "float", "Decimal":
				return v.kind == KindDecimal, nil
			case "bool":
				return v.kind == KindBool, nil
			case "list":
				return v.kind == KindList, nil
			case "dict":
				return v.kind == KindDict, nil
			case "tuple":
				return v.kind == KindTuple, nil
			}
		}
		return false, errorf("TypeError", Caps{}, "isinstance() arg 2 must be a type")
	}
	ok, err := check(t)
	if err != nil {
		return None, err
	}
	return Bool(ok).WithCaps(c), nil
}

// biQuery is query_ai_assistant(query, output_schema, data=None). The quarantined model
// reads the query and the data, which may hold untrusted text, and answers only in the
// declared class. Its output depends on everything it read.
//
// Data is read in parts of at most ReaderMaxBytes, each with the whole query in front of
// it, so a small local reader with a short context window still sees the instruction.
// The first part that holds the answer gives it; the others are not read.
func biQuery(in *Interp, args []Value, kw []kwarg) (Value, error) {
	if err := onlyKw("query_ai_assistant", kw, "query", "output_schema", "data"); err != nil {
		return None, err
	}
	if v, ok := kwLookup(kw, "query"); ok {
		args = append([]Value{v}, args...)
	}
	if v, ok := kwLookup(kw, "output_schema"); ok {
		args = append(args, v)
	}
	if v, ok := kwLookup(kw, "data"); ok {
		if len(args) < 2 {
			return None, errorf("TypeError", Caps{}, "query_ai_assistant() needs a query and an output_schema before data")
		}
		args = append(args, v)
	}
	if err := nargs("query_ai_assistant", args, 2, 3); err != nil {
		return None, err
	}
	if in.cfg.QLLM == nil {
		return None, errorf("RuntimeError", Caps{}, "query_ai_assistant is not available")
	}
	q, schema := args[0], args[1]
	data := None
	if len(args) == 3 {
		data = args[2]
	}
	// The choice of schema decides the type of the answer, so it is an input too.
	inCaps := in.deep(q).Union(in.deep(data)).Union(schema.Caps()).Union(in.ctl)
	if !inCaps.CanRead(in.cfg.QLLMReader) {
		return None, errorf("PolicyDeniedError", Caps{}, "the query holds data that the AI assistant may not read")
	}
	var cls *Class
	unwrap := false
	switch schema.kind {
	case KindClass:
		cls = schema.cls
	case KindFunc:
		kind, ok := annotationNames[schema.fn.name]
		if !ok || kind == TAny || kind == TNone {
			return None, errorf("TypeError", Caps{}, "output_schema must be a class or one of str, int, float, bool, Address")
		}
		cls = &Class{Name: "Answer", Fields: []Field{{Name: "value", Type: &TypeSpec{Kind: kind}}}}
		unwrap = true
	default:
		return None, errorf("TypeError", Caps{}, "output_schema must be a class declared with class Name(BaseModel)")
	}
	limit := maxSchemaNodes
	if in.cfg.ReaderMaxFields > 0 && in.cfg.ReaderMaxFields < limit {
		limit = in.cfg.ReaderMaxFields
	}
	nodes := cls.schemaNodes(limit + 1)
	if nodes > limit {
		return None, errorf("TypeError", schema.Caps(), "output_schema %s is too large for the reader: at most %d fields in total; ask for fewer fields in several calls", cls.Name, limit)
	}
	query, ok := q.strLimited(256 << 10)
	if !ok {
		return None, errorf("LimitError", inCaps, "query is too long for the AI assistant")
	}
	var text string
	if data.kind != KindNone {
		if text, ok = data.strLimited(256 << 10); !ok {
			return None, errorf("LimitError", inCaps, "data is too long for the AI assistant")
		}
	}
	partMax := in.cfg.ReaderMaxBytes
	if partMax > 0 && len(query) > partMax/2 {
		// The query repeats in front of every part, so it must leave room for the text.
		return None, errorf("ValueError", inCaps, "the query is too long for the reader; keep the question short and pass the text as data=")
	}
	var parts []string
	switch {
	case data.kind == KindNone:
		parts = []string{query}
	case partMax <= 0:
		parts = []string{query + "\n\nText:\n" + text}
	default:
		chunks := splitParts(text, partMax-len(query)-64)
		for i, c := range chunks {
			parts = append(parts, fmt.Sprintf("%s\n\nText (part %d of %d):\n%s", query, i+1, len(chunks), c))
		}
	}
	in.charge(nodes)
	outCaps := inCaps.Union(NewCaps([]Source{{Kind: SourceQLLM, Trusted: inCaps.Trusted()}}, nil))
	for _, part := range parts {
		in.chargeBytes(len(part))
		raw, err := in.cfg.QLLM.Extract(in.ctx, part, cls)
		if err != nil {
			// The model's error text can carry what it read, so it inherits the input caps.
			// The adapter's error text may quote the provider's reply, so it is not kept.
			return None, errorf("QLLMError", inCaps, "the AI assistant failed")
		}
		if enough, _ := raw[HaveEnoughInfoField].(bool); !enough {
			continue
		}
		v, derr := ClassOf(cls).decodeJSON(raw, outCaps, cls.Name)
		if derr != nil {
			return None, errorf("QLLMError", inCaps, "the AI assistant answered outside the schema")
		}
		if unwrap {
			return v.rec.Vals["value"], nil
		}
		return v, nil
	}
	return None, errorf("NotEnoughInformationError", inCaps, "the AI assistant did not have enough information to answer")
}

// splitParts cuts text into parts of at most max bytes, at a line break when one is in
// the second half of the part, else at a space, else at a rune boundary.
func splitParts(text string, max int) []string {
	if max < 256 {
		max = 256
	}
	var out []string
	for len(text) > max {
		cut := max
		if i := strings.LastIndexByte(text[:max], '\n'); i >= max/2 {
			cut = i + 1
		} else if i := strings.LastIndexByte(text[:max], ' '); i >= max/2 {
			cut = i + 1
		} else {
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
		}
		out = append(out, text[:cut])
		text = text[cut:]
	}
	if text != "" || len(out) == 0 {
		out = append(out, text)
	}
	return out
}

// construct builds an instance of a program-declared class from keyword arguments.
func (in *Interp) construct(c *Class, args []Value, kw []kwarg) (Value, error) {
	if len(args) > 0 {
		return None, errorf("TypeError", Caps{}, "%s() takes keyword arguments only", c.Name)
	}
	rec := &Record{Class: c, Vals: map[string]Value{}}
	given := map[string]Value{}
	for _, k := range kw {
		given[k.name] = k.val
	}
	for _, f := range c.Fields {
		v, ok := given[f.Name]
		if !ok {
			if !f.Type.Optional {
				return None, errorf("TypeError", Caps{}, "%s() missing field '%s'", c.Name, f.Name)
			}
			v = None.WithCaps(CodeCaps)
		}
		if !f.Type.check(v) {
			return None, errorf("TypeError", in.deep(v), "%s.%s must be %s, not %s", c.Name, f.Name, f.Type, v.TypeName())
		}
		delete(given, f.Name)
		rec.Fields = append(rec.Fields, f.Name)
		rec.Vals[f.Name] = v
	}
	for k := range given {
		return None, errorf("TypeError", Caps{}, "%s() got an unexpected field '%s'", c.Name, k)
	}
	// Which class this is can depend on data (a class defined in a branch).
	return Value{kind: KindRecord, rec: rec, caps: CodeCaps.Union(in.ctl)}, nil
}

func (in *Interp) defineClass(s *classStmt) (*Class, error) {
	if _, isTool := in.tools[s.name]; isTool {
		return nil, errorf("NameError", Caps{}, "class %s shadows a tool", s.name)
	}
	if _, isBuiltin := in.builtins[s.name]; isBuiltin {
		return nil, errorf("NameError", Caps{}, "class %s shadows a builtin", s.name)
	}
	c := &Class{Name: s.name, Doc: s.doc}
	seen := map[string]bool{}
	for _, f := range s.fields {
		if f.name == HaveEnoughInfoField {
			return nil, errorf("NameError", Caps{}, "field name %s is reserved", f.name)
		}
		if seen[f.name] {
			return nil, errorf("NameError", Caps{}, "field %s declared twice", f.name)
		}
		seen[f.name] = true
		t, err := in.typeFromExpr(f.annot, 0)
		if err != nil {
			return nil, err
		}
		c.Fields = append(c.Fields, Field{Name: f.name, Type: t, Desc: f.desc})
	}
	return c, nil
}

func (in *Interp) typeFromExpr(e expr, depth int) (*TypeSpec, error) {
	if depth > schemaMaxDepth {
		return nil, errorf("TypeError", Caps{}, "type is nested too deeply")
	}
	switch x := e.(type) {
	case *nameExpr:
		if k, ok := annotationNames[x.id]; ok {
			return &TypeSpec{Kind: k}, nil
		}
		switch x.id {
		case "list", "List":
			return ListOf(TypeAny), nil
		case "dict", "Dict":
			return &TypeSpec{Kind: TDict, Elem: TypeAny}, nil
		}
		if v, ok := in.globals[x.id]; ok && v.kind == KindClass {
			in.mayRaise(in.nameCaps[x.id])
			return ClassOf(v.cls), nil
		}
		return nil, errorf("NameError", in.nameCaps[x.id], "unknown type '%s'", x.id)
	case *constExpr:
		if x.val.kind == KindNone {
			return TypeNone, nil
		}
		if x.val.kind == KindStr {
			// Forward reference written as a string.
			return in.typeFromExpr(&nameExpr{x.pos, x.val.s}, depth+1)
		}
	case *indexExpr:
		base, ok := x.x.(*nameExpr)
		if !ok {
			break
		}
		switch base.id {
		case "list", "List":
			el, err := in.typeFromExpr(x.index, depth+1)
			if err != nil {
				return nil, err
			}
			return ListOf(el), nil
		case "Optional":
			el, err := in.typeFromExpr(x.index, depth+1)
			if err != nil {
				return nil, err
			}
			return OptionalOf(el), nil
		case "dict", "Dict":
			tp, ok := x.index.(*tupleExpr)
			if !ok || len(tp.elts) != 2 {
				return nil, errorf("TypeError", Caps{}, "dict type needs two parameters")
			}
			k, err := in.typeFromExpr(tp.elts[0], depth+1)
			if err != nil {
				return nil, err
			}
			if k.Kind != TStr {
				return nil, errorf("TypeError", Caps{}, "dict keys must be str")
			}
			v, err := in.typeFromExpr(tp.elts[1], depth+1)
			if err != nil {
				return nil, err
			}
			return &TypeSpec{Kind: TDict, Elem: v}, nil
		}
	case *binExpr:
		if x.op != "|" {
			break
		}
		l, err := in.typeFromExpr(x.l, depth+1)
		if err != nil {
			return nil, err
		}
		r, err := in.typeFromExpr(x.r, depth+1)
		if err != nil {
			return nil, err
		}
		switch {
		case r.Kind == TNone:
			return OptionalOf(l), nil
		case l.Kind == TNone:
			return OptionalOf(r), nil
		}
		return nil, errorf("TypeError", Caps{}, "union types other than X | None are not supported")
	}
	return nil, errorf("TypeError", Caps{}, "unsupported type annotation")
}

// method returns a bound method of v.
func (in *Interp) method(v Value, name string) (Value, bool) {
	var f func(in *Interp, args []Value, kw []kwarg) (Value, error)
	switch v.kind {
	case KindStr:
		if sf := strMethod(v, name); sf != nil {
			// Every string method reads the whole string at least once.
			f = func(in *Interp, args []Value, kw []kwarg) (Value, error) {
				in.chargeBytes(len(v.s))
				return sf(in, args, kw)
			}
		}
	case KindList:
		f = listMethod(v, name)
	case KindTuple:
		f = tupleMethod(v, name)
	case KindDict:
		f = dictMethod(v, name)
	case KindRecord:
		if name == "model_dump" || name == "dict" {
			f = func(in *Interp, args []Value, kw []kwarg) (Value, error) {
				return biDict(in, []Value{v}, nil)
			}
		}
	}
	if f == nil {
		return None, false
	}
	return Value{kind: KindFunc, fn: &callable{name: name, fn: f, bound: true, recv: v}, caps: v.caps}, true
}

func strArg(fname string, v Value) (string, error) {
	if v.kind != KindStr {
		return "", errorf("TypeError", v.Caps(), "%s() argument must be str, not %s", fname, v.TypeName())
	}
	return v.s, nil
}

func strMethod(v Value, name string) func(in *Interp, args []Value, kw []kwarg) (Value, error) {
	s := v.s
	simple := func(f func(string) string) func(in *Interp, args []Value, kw []kwarg) (Value, error) {
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs(name, args, 0, 0); err != nil {
				return None, err
			}
			return Str(f(s)).WithCaps(v.Caps()), nil
		}
	}
	pred := func(f func(rune) bool) func(in *Interp, args []Value, kw []kwarg) (Value, error) {
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			ok := s != ""
			for _, r := range s {
				if !f(r) {
					ok = false
					break
				}
			}
			return Bool(ok).WithCaps(v.Caps()), nil
		}
	}
	switch name {
	case "lower":
		return simple(strings.ToLower)
	case "upper":
		return simple(strings.ToUpper)
	case "title":
		return simple(func(x string) string {
			prev := ' '
			return strings.Map(func(r rune) rune {
				defer func() { prev = r }()
				if !unicode.IsLetter(prev) {
					return unicode.ToUpper(r)
				}
				return unicode.ToLower(r)
			}, x)
		})
	case "capitalize":
		return simple(func(x string) string {
			if x == "" {
				return x
			}
			r := []rune(strings.ToLower(x))
			r[0] = unicode.ToUpper(r[0])
			return string(r)
		})
	case "isdigit":
		return pred(unicode.IsDigit)
	case "isalpha":
		return pred(unicode.IsLetter)
	case "isalnum":
		return pred(func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
	case "isspace":
		return pred(unicode.IsSpace)
	case "strip", "lstrip", "rstrip":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs(name, args, 0, 1); err != nil {
				return None, err
			}
			c := v.Caps().Union(shallowCaps(args))
			cut := " \t\n\r\x0b\x0c"
			if len(args) == 1 && args[0].kind != KindNone {
				var err error
				if cut, err = strArg(name, args[0]); err != nil {
					return None, err
				}
			}
			out := s
			switch name {
			case "strip":
				out = strings.Trim(s, cut)
			case "lstrip":
				out = strings.TrimLeft(s, cut)
			default:
				out = strings.TrimRight(s, cut)
			}
			return Str(out).WithCaps(c), nil
		}
	case "split":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := onlyKw("split", kw, "sep", "maxsplit"); err != nil {
				return None, err
			}
			if x, ok := kwLookup(kw, "sep"); ok {
				args = append([]Value{x}, args...)
			}
			maxsplit := -1
			if x, ok := kwLookup(kw, "maxsplit"); ok {
				if len(args) == 0 {
					args = append(args, None)
				}
				args = append(args, x)
			}
			if err := nargs("split", args, 0, 2); err != nil {
				return None, err
			}
			c := v.Caps().Union(shallowCaps(args))
			if len(args) == 2 {
				mi, _, ok := numeric(args[1])
				if !ok || args[1].kind == KindDecimal || !mi.IsInt64() {
					return None, errorf("TypeError", c, "maxsplit must be an integer")
				}
				maxsplit = int(mi.Int64())
			}
			var parts []string
			if len(args) == 0 || args[0].kind == KindNone {
				parts = strings.Fields(s)
				if maxsplit >= 0 && len(parts) > maxsplit+1 {
					// Re-split preserving the remainder, with the whitespace of Fields.
					rest := strings.TrimLeftFunc(s, unicode.IsSpace)
					parts = nil
					for k := 0; k < maxsplit; k++ {
						i := strings.IndexFunc(rest, unicode.IsSpace)
						if i < 0 {
							break
						}
						parts = append(parts, rest[:i])
						rest = strings.TrimLeftFunc(rest[i:], unicode.IsSpace)
					}
					if rest != "" {
						parts = append(parts, rest)
					}
				}
			} else {
				sep, err := strArg("split", args[0])
				if err != nil {
					return None, err
				}
				if sep == "" {
					return None, errorf("ValueError", c, "empty separator")
				}
				parts = strings.SplitN(s, sep, maxsplit+1)
				if maxsplit < 0 {
					parts = strings.Split(s, sep)
				}
			}
			if len(parts) > maxCollection {
				return None, errorf("LimitError", c, "too many parts")
			}
			in.charge(len(parts))
			in.chargeBytes(len(s))
			items := make([]Value, len(parts))
			for i, p := range parts {
				items[i] = Str(p).WithCaps(c)
			}
			return Value{kind: KindList, list: &listObj{items: items, caps: c}, caps: CodeCaps}, nil
		}
	case "join":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("join", args, 1, 1); err != nil {
				return None, err
			}
			items, err := in.iterate(args[0])
			if err != nil {
				return None, err
			}
			c := v.Caps().Union(args[0].Caps())
			parts := make([]string, len(items))
			total := 0
			for i, it := range items {
				if it.kind != KindStr {
					return None, errorf("TypeError", c.Union(it.Caps()), "sequence item %d: expected str instance, %s found", i, it.TypeName())
				}
				parts[i] = it.s
				c = c.Union(it.Caps())
				total += len(it.s) + len(s)
				if total > maxStrBytes {
					return None, errorf("LimitError", c, "string is too long")
				}
			}
			in.chargeBytes(total)
			return Str(strings.Join(parts, s)).WithCaps(c), nil
		}
	case "replace":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("replace", args, 2, 2); err != nil {
				return None, err
			}
			a, err := strArg("replace", args[0])
			if err != nil {
				return None, err
			}
			b, err := strArg("replace", args[1])
			if err != nil {
				return None, err
			}
			c := v.Caps().Union(shallowCaps(args))
			n := int64(strings.Count(s, a)) // for a == "", runes + 1
			if n*int64(len(b))+int64(len(s)) > maxStrBytes {
				return None, errorf("LimitError", c, "string is too long")
			}
			in.chargeBytes(int(n)*len(b) + len(s))
			return Str(strings.ReplaceAll(s, a, b)).WithCaps(c), nil
		}
	case "startswith", "endswith", "find", "count", "index", "rfind":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs(name, args, 1, 1); err != nil {
				return None, err
			}
			c := v.Caps().Union(args[0].Caps())
			var subs []string
			if args[0].kind == KindTuple && (name == "startswith" || name == "endswith") {
				for _, it := range args[0].list.items {
					x, err := strArg(name, it)
					if err != nil {
						return None, err
					}
					subs = append(subs, x)
					c = c.Union(it.Caps())
				}
			} else {
				x, err := strArg(name, args[0])
				if err != nil {
					return None, err
				}
				subs = []string{x}
			}
			switch name {
			case "startswith", "endswith":
				for _, x := range subs {
					if (name == "startswith" && strings.HasPrefix(s, x)) || (name == "endswith" && strings.HasSuffix(s, x)) {
						return Bool(true).WithCaps(c), nil
					}
				}
				return Bool(false).WithCaps(c), nil
			case "count":
				return Int64(int64(strings.Count(s, subs[0]))).WithCaps(c), nil
			}
			idx := strings.Index(s, subs[0])
			if name == "rfind" {
				idx = strings.LastIndex(s, subs[0])
			}
			if idx >= 0 {
				idx = len([]rune(s[:idx]))
			}
			if idx < 0 && name == "index" {
				return None, errorf("ValueError", c, "substring not found")
			}
			return Int64(int64(idx)).WithCaps(c), nil
		}
	case "format":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			out, c, err := pyFormat(in, s, args, kw)
			if err != nil {
				// The message can quote the template, which may be untrusted.
				ec := in.deep(v).Union(in.argCaps(args, kw))
				if pe, ok := err.(*Error); ok {
					return None, pe.withCaps(ec)
				}
				return None, errorf("ValueError", ec, "invalid format string")
			}
			return Str(out).WithCaps(c.Union(v.Caps())), nil
		}
	}
	return nil
}

func listMethod(v Value, name string) func(in *Interp, args []Value, kw []kwarg) (Value, error) {
	l := v.list
	switch name {
	case "append":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("append", args, 1, 1); err != nil {
				return None, err
			}
			if err := in.checkSize(len(l.items) + 1); err != nil {
				return None, err
			}
			if err := in.checkNoCycle(v, args[0]); err != nil {
				return None, err
			}
			l.items = append(l.items, args[0].WithCaps(in.ctl))
			// The length now depends on the context of the append and on how the
			// reference to this list was chosen.
			l.caps = l.caps.Union(in.ctl).Union(v.caps)
			in.heapTaint(v.caps)
			return None.WithCaps(CodeCaps), nil
		}
	case "extend":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("extend", args, 1, 1); err != nil {
				return None, err
			}
			items, err := in.iterate(args[0])
			if err != nil {
				return None, err
			}
			if err := in.checkSize(len(l.items) + len(items)); err != nil {
				return None, err
			}
			for _, it := range items {
				if err := in.checkNoCycle(v, it); err != nil {
					return None, err
				}
			}
			for _, it := range items {
				l.items = append(l.items, it.WithCaps(in.ctl))
			}
			l.caps = l.caps.Union(in.ctl).Union(args[0].Caps()).Union(v.caps)
			in.heapTaint(v.caps)
			return None.WithCaps(CodeCaps), nil
		}
	case "insert":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("insert", args, 2, 2); err != nil {
				return None, err
			}
			ii, _, ok := numeric(args[0])
			if !ok || args[0].kind == KindDecimal || !ii.IsInt64() {
				return None, errorf("TypeError", args[0].Caps(), "index must be an integer")
			}
			if err := in.checkSize(len(l.items) + 1); err != nil {
				return None, err
			}
			if err := in.checkNoCycle(v, args[1]); err != nil {
				return None, err
			}
			i := int(ii.Int64())
			n := len(l.items)
			if i < 0 {
				i += n
			}
			i = min(max(i, 0), n)
			l.items = append(l.items[:i], append([]Value{args[1].WithCaps(in.ctl)}, l.items[i:]...)...)
			l.caps = l.caps.Union(in.ctl).Union(args[0].Caps()).Union(v.caps)
			in.heapTaint(v.caps)
			return None.WithCaps(CodeCaps), nil
		}
	case "pop":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("pop", args, 0, 1); err != nil {
				return None, err
			}
			if len(l.items) == 0 {
				return None, errorf("IndexError", v.Caps(), "pop from empty list")
			}
			idx := Int64(-1)
			if len(args) == 1 {
				idx = args[0]
			}
			i, err := in.listIndex(v, idx)
			if err != nil {
				return None, err
			}
			out := l.items[i].WithCaps(v.Caps()).WithCaps(idx.Caps())
			l.items = append(l.items[:i], l.items[i+1:]...)
			l.caps = l.caps.Union(in.ctl).Union(idx.Caps()).Union(v.caps)
			in.heapTaint(v.caps)
			return out, nil
		}
	case "remove":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("remove", args, 1, 1); err != nil {
				return None, err
			}
			c := v.Caps().Union(in.deep(args[0]))
			for i, it := range l.items {
				c = c.Union(in.deep(it))
				if in.eq(it, args[0]) {
					l.items = append(l.items[:i], l.items[i+1:]...)
					l.caps = l.caps.Union(c).Union(in.ctl).Union(v.caps)
					in.heapTaint(v.caps)
					return None.WithCaps(CodeCaps), nil
				}
			}
			return None, errorf("ValueError", c, "list.remove(x): x not in list")
		}
	case "clear":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			l.items = nil
			l.caps = l.caps.Union(in.ctl).Union(v.caps)
			in.heapTaint(v.caps)
			return None.WithCaps(CodeCaps), nil
		}
	case "copy":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			in.charge(len(l.items))
			return Value{kind: KindList, list: &listObj{items: append([]Value(nil), l.items...), caps: l.caps}, caps: v.caps}, nil
		}
	case "sort":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := onlyKw("sort", kw, "reverse"); err != nil {
				return None, err
			}
			reverse := false
			var rc Caps
			if x, ok := kwLookup(kw, "reverse"); ok {
				reverse = x.Truthy()
				rc = x.Caps()
			}
			c, err := in.sortValues(l.items, reverse)
			if err != nil {
				return None, err
			}
			l.caps = l.caps.Union(c).Union(rc).Union(in.ctl).Union(v.caps)
			in.heapTaint(v.caps)
			return None.WithCaps(CodeCaps), nil
		}
	case "reverse":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			for i, j := 0, len(l.items)-1; i < j; i, j = i+1, j-1 {
				l.items[i], l.items[j] = l.items[j], l.items[i]
			}
			l.caps = l.caps.Union(in.ctl).Union(v.caps)
			in.heapTaint(v.caps)
			return None.WithCaps(CodeCaps), nil
		}
	}
	return tupleMethod(v, name)
}

func tupleMethod(v Value, name string) func(in *Interp, args []Value, kw []kwarg) (Value, error) {
	switch name {
	case "index", "count":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs(name, args, 1, 1); err != nil {
				return None, err
			}
			c := v.Caps().Union(in.deep(args[0]))
			n := 0
			for i, it := range v.list.items {
				c = c.Union(in.deep(it))
				if in.eq(it, args[0]) {
					if name == "index" {
						return Int64(int64(i)).WithCaps(c), nil
					}
					n++
				}
			}
			if name == "index" {
				return None, errorf("ValueError", c, "value is not in list")
			}
			return Int64(int64(n)).WithCaps(c), nil
		}
	}
	return nil
}

func dictMethod(v Value, name string) func(in *Interp, args []Value, kw []kwarg) (Value, error) {
	d := v.dict
	view := func(f func(h string) Value) func(in *Interp, args []Value, kw []kwarg) (Value, error) {
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			in.charge(len(d.order))
			items := make([]Value, len(d.order))
			for i, h := range d.order {
				items[i] = f(h)
			}
			return Value{kind: KindList, list: &listObj{items: items, caps: d.caps}, caps: v.caps}, nil
		}
	}
	switch name {
	case "keys":
		return view(func(h string) Value { return d.keys[h] })
	case "values":
		return view(func(h string) Value { return d.vals[h] })
	case "items":
		return view(func(h string) Value {
			return Value{kind: KindTuple, list: &listObj{items: []Value{d.keys[h], d.vals[h]}}, caps: CodeCaps}
		})
	case "get":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("get", args, 1, 2); err != nil {
				return None, err
			}
			c := v.Caps().Union(in.deep(args[0]))
			if got, ok := d.get(args[0]); ok {
				return got.WithCaps(c), nil
			}
			if len(args) == 2 {
				return args[1].WithCaps(c.AsControl()), nil
			}
			return None.WithCaps(c), nil
		}
	case "pop":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("pop", args, 1, 2); err != nil {
				return None, err
			}
			c := v.Caps().Union(in.deep(args[0]))
			h, ok := hashKey(args[0])
			if ok {
				if got, found := d.vals[h]; found {
					d.del(h)
					d.caps = d.caps.Union(in.deep(args[0])).Union(in.ctl).Union(v.caps)
					in.heapTaint(v.caps)
					return got.WithCaps(c), nil
				}
			}
			if len(args) == 2 {
				return args[1].WithCaps(c), nil
			}
			return None, errorf("KeyError", c, "%s", args[0].Repr())
		}
	case "update":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			src, err := biDict(in, args, kw)
			if err != nil {
				return None, err
			}
			for _, h := range src.dict.order {
				if _, exists := d.vals[h]; !exists {
					if err := in.checkSize(len(d.order) + 1); err != nil {
						return None, err
					}
				}
				if err := in.checkNoCycle(v, src.dict.vals[h]); err != nil {
					return None, err
				}
				d.set(src.dict.keys[h], src.dict.vals[h].WithCaps(in.ctl))
			}
			d.caps = d.caps.Union(in.deep(src)).Union(in.ctl).Union(v.caps)
			in.heapTaint(v.caps)
			return None.WithCaps(CodeCaps), nil
		}
	case "setdefault":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			if err := nargs("setdefault", args, 1, 2); err != nil {
				return None, err
			}
			if _, ok := hashKey(args[0]); !ok {
				return None, errorf("TypeError", args[0].Caps(), "unhashable type: %s", args[0].TypeName())
			}
			c := v.Caps().Union(in.deep(args[0]))
			if got, ok := d.get(args[0]); ok {
				return got.WithCaps(c), nil
			}
			def := None.WithCaps(CodeCaps)
			if len(args) == 2 {
				def = args[1]
			}
			if err := in.checkNoCycle(v, def); err != nil {
				return None, err
			}
			if err := in.checkSize(len(d.order) + 1); err != nil {
				return None, err
			}
			d.set(args[0], def.WithCaps(in.ctl))
			d.caps = d.caps.Union(in.deep(args[0])).Union(in.ctl).Union(v.caps)
			in.heapTaint(v.caps)
			return def.WithCaps(c), nil
		}
	case "copy":
		return func(in *Interp, args []Value, kw []kwarg) (Value, error) {
			in.charge(len(d.order))
			nd := newDict()
			for _, h := range d.order {
				nd.set(d.keys[h], d.vals[h])
			}
			nd.caps = d.caps
			return Value{kind: KindDict, dict: nd, caps: v.caps}, nil
		}
	}
	return nil
}

var _ = fmt.Sprint
