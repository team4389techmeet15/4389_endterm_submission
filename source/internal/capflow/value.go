package capflow

import (
	"fmt"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Kind is the dynamic type of a Value.
type Kind int

const (
	KindNone Kind = iota
	KindBool
	KindInt
	KindDecimal
	KindStr
	KindList
	KindTuple
	KindDict
	KindRecord
	KindClass
	KindFunc
	KindType
)

func (k Kind) String() string {
	switch k {
	case KindNone:
		return "NoneType"
	case KindBool:
		return "bool"
	case KindInt:
		return "int"
	case KindDecimal:
		return "float"
	case KindStr:
		return "str"
	case KindList:
		return "list"
	case KindTuple:
		return "tuple"
	case KindDict:
		return "dict"
	case KindRecord:
		return "object"
	case KindClass:
		return "class"
	case KindFunc:
		return "function"
	case KindType:
		return "type"
	}
	return "unknown"
}

// Value is one program value with its Caps. Ints are arbitrary precision. Python floats
// are exact decimals (big.Rat), so token amounts never round.
type Value struct {
	kind Kind
	b    bool
	i    *big.Int
	d    *big.Rat
	s    string
	list *listObj
	dict *dictObj
	rec  *Record
	cls  *Class
	fn   *callable
	typ  *TypeSpec
	caps Caps
}

type listObj struct {
	items []Value
	// caps holds what changed the structure of the list: appends made in a tainted
	// context and the caps of appended items. A list read anywhere carries these.
	caps Caps
}

// dictObj is an insertion-ordered dict. Keys are hashed by hashKey; order holds the
// hashes in insertion order.
type dictObj struct {
	order []string
	keys  map[string]Value
	vals  map[string]Value
	caps  Caps
}

// Record is an instance of a declared class: a Q-LLM result or a tool result.
type Record struct {
	Class  *Class
	Fields []string
	Vals   map[string]Value
}

// None is the None value with public caps.
var None = Value{kind: KindNone}

// Kind returns the dynamic type.
func (v Value) Kind() Kind { return v.kind }

// Caps returns the capabilities of the value, including those of a mutable container.
func (v Value) Caps() Caps {
	c := v.caps
	if v.list != nil {
		c = c.Union(v.list.caps)
	}
	if v.dict != nil {
		c = c.Union(v.dict.caps)
	}
	return c
}

// DeepCaps returns the union of the value's caps and of every element it holds. Each
// container is visited once, so shared substructure costs linear time.
func (v Value) DeepCaps() Caps {
	return v.deepCaps(map[any]bool{})
}

func (v Value) deepCaps(seen map[any]bool) Caps {
	var n int
	return v.deepCapsN(seen, &n)
}

// deepCapsN is deepCaps that counts every node visited, scalars included.
func (v Value) deepCapsN(seen map[any]bool, n *int) Caps {
	*n++
	c := v.Caps()
	switch v.kind {
	case KindList, KindTuple:
		if seen[v.list] {
			return c
		}
		seen[v.list] = true
		for _, it := range v.list.items {
			c = c.Union(it.deepCapsN(seen, n))
		}
	case KindDict:
		if seen[v.dict] {
			return c
		}
		seen[v.dict] = true
		for _, h := range v.dict.order {
			c = c.Union(v.dict.keys[h].deepCapsN(seen, n)).Union(v.dict.vals[h].deepCapsN(seen, n))
		}
	case KindRecord:
		if seen[v.rec] {
			return c
		}
		seen[v.rec] = true
		for _, f := range v.rec.Fields {
			c = c.Union(v.rec.Vals[f].deepCapsN(seen, n))
		}
	}
	return c
}

// walkBudget bounds the nodes that equality, ordering and hashing visit in one call.
// Shared substructure can make a small value exponentially large when walked as a
// tree; past the budget the walk panics with errBudget, which Exec turns into a
// LimitError.
const walkBudget = 1_000_000

type budget struct {
	n  int
	in *Interp // when set, every node is also charged as a step
}

func (b *budget) spend() {
	b.n++
	if b.in != nil {
		b.in.charge(1)
	}
	if b.n > walkBudget {
		panic(errBudget)
	}
}

// WithCaps returns v with c added to its own caps.
func (v Value) WithCaps(c Caps) Value {
	v.caps = v.caps.Union(c)
	return v
}

// Constructors. Each returns a value with no sources; the interpreter adds caps.

func Bool(b bool) Value         { return Value{kind: KindBool, b: b} }
func Str(s string) Value        { return Value{kind: KindStr, s: s} }
func Int(i *big.Int) Value      { return Value{kind: KindInt, i: new(big.Int).Set(i)} }
func Int64(i int64) Value       { return Value{kind: KindInt, i: big.NewInt(i)} }
func Decimal(d *big.Rat) Value  { return Value{kind: KindDecimal, d: new(big.Rat).Set(d)} }
func List(items []Value) Value  { return Value{kind: KindList, list: &listObj{items: items}} }
func Tuple(items []Value) Value { return Value{kind: KindTuple, list: &listObj{items: items}} }

// Dict builds a dict with string keys in the given order.
func Dict(keys []string, vals map[string]Value) Value {
	d := newDict()
	for _, k := range keys {
		d.set(Str(k), vals[k])
	}
	return Value{kind: KindDict, dict: d}
}

func newDict() *dictObj {
	return &dictObj{keys: map[string]Value{}, vals: map[string]Value{}}
}

func (d *dictObj) set(k, v Value) {
	h, _ := hashKey(k)
	if _, ok := d.vals[h]; !ok {
		d.order = append(d.order, h)
		d.keys[h] = k // an equal later key does not replace the first one
	}
	d.vals[h] = v
}

func (d *dictObj) get(k Value) (Value, bool) {
	h, ok := hashKey(k)
	if !ok {
		return None, false
	}
	v, found := d.vals[h]
	return v, found
}

func (d *dictObj) del(h string) {
	delete(d.keys, h)
	delete(d.vals, h)
	for i, o := range d.order {
		if o == h {
			d.order = append(d.order[:i:i], d.order[i+1:]...)
			break
		}
	}
}

// hashKey returns a canonical key for a hashable value. Numbers that compare equal hash
// equal, as in Python (1 == 1.0 == True).
// maxKeyBytes bounds the canonical form of a dict key, so hashing a key costs bounded
// work. A larger tuple key is unhashable.
const maxKeyBytes = 4096

func hashKey(k Value) (string, bool) {
	left := maxKeyBytes
	return hashKeyB(k, &left)
}

// hashKeyB builds the canonical key while spending from *left, and gives up as soon as
// the key would pass maxKeyBytes, so refusing a huge key costs bounded work too.
func hashKeyB(k Value, left *int) (string, bool) {
	take := func(s string) (string, bool) {
		if len(s) > *left {
			return "", false
		}
		*left -= len(s)
		return s, true
	}
	switch k.kind {
	case KindNone:
		return take("N")
	case KindBool:
		if k.b {
			return take("n1")
		}
		return take("n0")
	case KindInt:
		if k.i.BitLen() > 4*maxKeyBytes {
			return "", false
		}
		return take("n" + k.i.String())
	case KindDecimal:
		if k.d.Num().BitLen()+k.d.Denom().BitLen() > 4*maxKeyBytes {
			return "", false
		}
		if k.d.IsInt() {
			return take("n" + k.d.Num().String())
		}
		return take("n" + k.d.RatString())
	case KindStr:
		if len(k.s)+1 > *left {
			return "", false
		}
		return take("s" + k.s)
	case KindTuple:
		var b strings.Builder
		b.WriteString("t(")
		for _, it := range k.list.items {
			h, ok := hashKeyB(it, left)
			if !ok {
				return "", false
			}
			fmt.Fprintf(&b, "%d:%s", len(h), h)
		}
		b.WriteString(")")
		if _, ok := take("t()"); !ok {
			return "", false
		}
		return b.String(), true
	}
	return "", false
}

// Accessors for tools and policies.

// AsStr returns the string and whether v is a str.
func (v Value) AsStr() (string, bool) { return v.s, v.kind == KindStr }

// AsBool returns the bool and whether v is a bool.
func (v Value) AsBool() (bool, bool) { return v.b, v.kind == KindBool }

// AsInt returns a copy of the int and whether v is an int (bools are not ints here).
func (v Value) AsInt() (*big.Int, bool) {
	if v.kind != KindInt {
		return nil, false
	}
	return new(big.Int).Set(v.i), true
}

// AsDecimal returns v as an exact rational when v is an int or a float.
func (v Value) AsDecimal() (*big.Rat, bool) {
	switch v.kind {
	case KindInt:
		return new(big.Rat).SetInt(v.i), true
	case KindDecimal:
		return new(big.Rat).Set(v.d), true
	}
	return nil, false
}

// Items returns the elements of a list or tuple.
func (v Value) Items() ([]Value, bool) {
	if v.kind != KindList && v.kind != KindTuple {
		return nil, false
	}
	return append([]Value(nil), v.list.items...), true
}

// Field returns a record field or a dict entry.
func (v Value) Field(name string) (Value, bool) {
	switch v.kind {
	case KindRecord:
		f, ok := v.rec.Vals[name]
		return f, ok
	case KindDict:
		return v.dict.get(Str(name))
	}
	return None, false
}

// Truthy is Python truthiness.
func (v Value) Truthy() bool {
	switch v.kind {
	case KindNone:
		return false
	case KindBool:
		return v.b
	case KindInt:
		return v.i.Sign() != 0
	case KindDecimal:
		return v.d.Sign() != 0
	case KindStr:
		return v.s != ""
	case KindList, KindTuple:
		return len(v.list.items) > 0
	case KindDict:
		return len(v.dict.order) > 0
	}
	return true
}

// TypeName is the Python type name for error messages.
func (v Value) TypeName() string {
	switch v.kind {
	case KindRecord:
		return v.rec.Class.Name
	case KindClass:
		return "type"
	}
	return v.kind.String()
}

// String renders the value like Python str(). It is shown only to the user or a tool,
// never to the P-LLM.
func (v Value) String() string {
	switch v.kind {
	case KindStr:
		return v.s
	}
	return v.Repr()
}

// Repr renders the value like Python repr(). Output past maxStrBytes is cut and ends
// with "...".
func (v Value) Repr() string {
	s, _ := v.reprLimited(maxStrBytes)
	return s
}

// String renders like str(), cut like Repr.
func (v Value) strLimited(limit int) (string, bool) {
	if v.kind == KindStr {
		return v.s, len(v.s) <= limit
	}
	return v.reprLimited(limit)
}

// reprLimited renders at most limit bytes. ok is false when the output was cut. Every
// node writes at least one byte, so the work is bounded by limit.
func (v Value) reprLimited(limit int) (string, bool) {
	w := &limWriter{limit: limit}
	v.reprTo(w)
	if w.over {
		return w.b.String() + "...", false
	}
	return w.b.String(), true
}

type limWriter struct {
	b     strings.Builder
	limit int
	over  bool
}

func (w *limWriter) write(s string) {
	if w.over {
		return
	}
	if w.b.Len()+len(s) > w.limit {
		w.b.WriteString(s[:w.limit-w.b.Len()])
		w.over = true
		return
	}
	w.b.WriteString(s)
}

func (v Value) reprTo(w *limWriter) {
	if w.over {
		return
	}
	switch v.kind {
	case KindList, KindTuple:
		open, close := "[", "]"
		if v.kind == KindTuple {
			open, close = "(", ")"
		}
		w.write(open)
		for i, it := range v.list.items {
			if w.over {
				return
			}
			if i > 0 {
				w.write(", ")
			}
			it.reprTo(w)
		}
		if v.kind == KindTuple && len(v.list.items) == 1 {
			w.write(",")
		}
		w.write(close)
		return
	case KindDict:
		w.write("{")
		for i, h := range v.dict.order {
			if w.over {
				return
			}
			if i > 0 {
				w.write(", ")
			}
			v.dict.keys[h].reprTo(w)
			w.write(": ")
			v.dict.vals[h].reprTo(w)
		}
		w.write("}")
		return
	case KindRecord:
		w.write(v.rec.Class.Name + "(")
		for i, f := range v.rec.Fields {
			if w.over {
				return
			}
			if i > 0 {
				w.write(", ")
			}
			w.write(f + "=")
			v.rec.Vals[f].reprTo(w)
		}
		w.write(")")
		return
	}
	w.write(v.reprScalar())
}

func (v Value) reprScalar() string {
	switch v.kind {
	case KindNone:
		return "None"
	case KindBool:
		if v.b {
			return "True"
		}
		return "False"
	case KindInt:
		return v.i.String()
	case KindDecimal:
		return formatDecimal(v.d)
	case KindStr:
		return pyQuote(v.s)
	case KindClass:
		return "<class '" + v.cls.Name + "'>"
	case KindFunc:
		return "<function " + v.fn.name + ">"
	case KindType:
		return "<type " + v.typ.String() + ">"
	}
	return "?"
}

func pyQuote(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	var b strings.Builder
	b.WriteString(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case string(r) == q:
			b.WriteString(`\` + q)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r == utf8.RuneError || !unicode.IsPrint(r):
			// Format, bidi, invisible and separator characters are shown escaped, so
			// untrusted text cannot reorder or hide text in a confirmation.
			if r > 0xffff {
				fmt.Fprintf(&b, `\U%08x`, r)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(q)
	return b.String()
}

// formatDecimal prints an exact decimal without trailing zeros. A value with no finite
// decimal form is printed with 18 fractional digits, like wei precision.
func formatDecimal(d *big.Rat) string {
	if d.IsInt() {
		return d.Num().String() + ".0"
	}
	// Finite decimal iff the reduced denominator is 2^a * 5^b; it then needs max(a, b)
	// fractional digits.
	den := new(big.Int).Set(d.Denom())
	a := int(den.TrailingZeroBits())
	den.Rsh(den, uint(a))
	b := 0
	// Divide by 5^26 (fits in a word) while possible, then by 5.
	five26 := new(big.Int).Exp(big.NewInt(5), big.NewInt(26), nil)
	five := big.NewInt(5)
	for _, step := range []struct {
		div *big.Int
		n   int
	}{{five26, 26}, {five, 1}} {
		for {
			q, r := new(big.Int).QuoRem(den, step.div, new(big.Int))
			if r.Sign() != 0 {
				break
			}
			den = q
			b += step.n
		}
	}
	if den.Cmp(big.NewInt(1)) == 0 {
		return d.FloatString(max(a, b))
	}
	s := d.FloatString(18)
	s = strings.TrimRight(s, "0")
	if strings.HasSuffix(s, ".") {
		s += "0"
	}
	return s
}
