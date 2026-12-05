package capflow

import (
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// specRe is the supported format-spec subset: [[fill]align][width][,][.precision][type].
var specRe = regexp.MustCompile(`^(?:(.)?([<>^]))?(\d{0,3})(,)?(?:\.(\d{1,2}))?([dfs%]?)$`)

// formatValue applies a format spec, like Python format(v, spec).
func formatValue(v Value, spec string) (string, *Error) {
	if spec == "" {
		out, ok := v.strLimited(maxStrBytes)
		if !ok {
			return "", errorf("LimitError", v.DeepCaps(), "string is too long")
		}
		return out, nil
	}
	m := specRe.FindStringSubmatch(spec)
	if m == nil {
		return "", errorf("ValueError", Caps{}, "format spec %q is not supported; use [align][width][,][.precision][d|f|s|%%]", spec)
	}
	fill, align, width, comma, prec, typ := m[1], m[2], m[3], m[4] == ",", m[5], m[6]
	var body string
	switch typ {
	case "s":
		if v.kind != KindStr {
			return "", errorf("ValueError", v.Caps(), "format code 's' needs a str")
		}
		body = v.s
	case "d":
		if v.kind != KindInt && v.kind != KindBool {
			return "", errorf("ValueError", v.Caps(), "format code 'd' needs an int")
		}
		i, _, _ := numeric(v)
		body = groupDigits(i.String(), comma)
	case "f", "%":
		i, r, ok := numeric(v)
		if !ok {
			return "", errorf("ValueError", v.Caps(), "format code '%s' needs a number", typ)
		}
		x := new(big.Rat).Set(toRat(i, r))
		if typ == "%" {
			x.Mul(x, big.NewRat(100, 1))
		}
		p := 6
		if prec != "" {
			p, _ = strconv.Atoi(prec)
		}
		body = groupDigits(fixedHalfEven(x, p), comma)
		if typ == "%" {
			body += "%"
		}
	default:
		switch {
		case v.kind == KindDecimal && prec != "":
			p, _ := strconv.Atoi(prec)
			body = groupDigits(fixedHalfEven(v.d, p), comma)
		case v.kind == KindInt || v.kind == KindDecimal:
			body = groupDigits(v.String(), comma)
		default:
			if comma || prec != "" {
				if v.kind == KindStr && prec != "" && !comma {
					p, _ := strconv.Atoi(prec)
					rs := []rune(v.s)
					if len(rs) > p {
						rs = rs[:p]
					}
					body = string(rs)
					break
				}
				return "", errorf("ValueError", v.Caps(), "invalid format spec for %s", v.TypeName())
			}
			body = v.String()
		}
	}
	if width != "" {
		w, _ := strconv.Atoi(width)
		n := len([]rune(body))
		if n < w {
			if fill == "" {
				fill = " "
			}
			pad := w - n
			if align == "" {
				align = "<"
				if v.kind == KindInt || v.kind == KindDecimal {
					align = ">"
				}
			}
			switch align {
			case "<":
				body += strings.Repeat(fill, pad)
			case ">":
				body = strings.Repeat(fill, pad) + body
			case "^":
				body = strings.Repeat(fill, pad/2) + body + strings.Repeat(fill, pad-pad/2)
			}
		}
	}
	return body, nil
}

// fixedHalfEven formats x with p fractional digits, rounding half to even.
func fixedHalfEven(x *big.Rat, p int) string {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(p)), nil)
	y := new(big.Rat).Mul(x, new(big.Rat).SetInt(scale))
	n := roundHalfEven(y)
	neg := n.Sign() < 0
	n.Abs(n)
	s := n.String()
	if p > 0 {
		if len(s) <= p {
			s = strings.Repeat("0", p-len(s)+1) + s
		}
		s = s[:len(s)-p] + "." + s[len(s)-p:]
	}
	if neg && strings.Trim(s, "0.") != "" {
		s = "-" + s
	}
	return s
}

func groupDigits(s string, comma bool) string {
	if !comma {
		return s
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	intPart, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, frac = s[:i], s[i:]
	}
	var b strings.Builder
	for i, r := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	out := b.String() + frac
	if neg {
		out = "-" + out
	}
	return out
}

// pyFormat implements str.format with {}, {0} and {name} fields and optional specs.
func pyFormat(in *Interp, tmpl string, args []Value, kw []kwarg) (string, Caps, error) {
	var b strings.Builder
	c := Caps{}
	auto := 0
	for i := 0; i < len(tmpl); i++ {
		ch := tmpl[i]
		if ch == '{' && i+1 < len(tmpl) && tmpl[i+1] == '{' {
			b.WriteByte('{')
			i++
			continue
		}
		if ch == '}' && i+1 < len(tmpl) && tmpl[i+1] == '}' {
			b.WriteByte('}')
			i++
			continue
		}
		if ch != '{' {
			b.WriteByte(ch)
			continue
		}
		end := strings.IndexByte(tmpl[i:], '}')
		if end < 0 {
			return "", c, errorf("ValueError", Caps{}, "single '{' encountered in format string")
		}
		field := tmpl[i+1 : i+end]
		i += end
		name, spec, _ := strings.Cut(field, ":")
		var v Value
		switch {
		case name == "":
			if auto >= len(args) {
				return "", c, errorf("IndexError", Caps{}, "replacement index %d out of range", auto)
			}
			v = args[auto]
			auto++
		case name[0] >= '0' && name[0] <= '9':
			n, err := strconv.Atoi(name)
			if err != nil || n >= len(args) {
				return "", c, errorf("IndexError", Caps{}, "replacement index %s out of range", name)
			}
			v = args[n]
		default:
			found := false
			for _, k := range kw {
				if k.name == name {
					v, found = k.val, true
				}
			}
			if !found {
				return "", c, errorf("KeyError", Caps{}, "'%s'", name)
			}
		}
		c = c.Union(in.deep(v))
		// A field costs a step plus work proportional to the size of a number it
		// rounds and to the bytes it writes.
		in.charge(1 + numBits(v)/512)
		s, ferr := formatValue(v, spec)
		if ferr != nil {
			return "", c, ferr
		}
		in.chargeBytes(len(s))
		b.WriteString(s)
		if b.Len() > maxStrBytes {
			return "", c, errorf("LimitError", c, "string is too long")
		}
	}
	return b.String(), c, nil
}

// numBits is the size of a number in bits, 0 for other values.
func numBits(v Value) int {
	switch v.kind {
	case KindInt:
		return v.i.BitLen()
	case KindDecimal:
		return v.d.Num().BitLen() + v.d.Denom().BitLen()
	}
	return 0
}
