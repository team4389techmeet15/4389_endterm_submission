package capflow

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func run(t *testing.T, cfg Config, src string) (*Interp, error) {
	t.Helper()
	in, err := NewInterp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return in, in.Exec(context.Background(), src)
}

func printed(in *Interp) string {
	var parts []string
	for _, o := range in.Outputs() {
		parts = append(parts, o.Text)
	}
	return strings.Join(parts, "\n")
}

func TestLanguage(t *testing.T) {
	cases := []struct {
		name, src, want string
	}{
		{"arith", "print(1 + 2 * 3, 7 // 2, -7 // 2, 7 % 3, -7 % 3, 2 ** 10)", "7 3 -4 1 2 1024"},
		{"exact decimals", "print(0.1 + 0.2, 0.1 + 0.2 == 0.3, 1 / 4, 10 / 4)", "0.3 True 0.25 2.5"},
		{"big ints", "print(10 ** 30 + 1)", "1000000000000000000000000000001"},
		{"strings", `s = "Hello, World"; print(s.lower(), s.split(", "), "-".join(["a", "b"]), s[0:5], s[::-1][:3])`, "hello, world ['Hello', 'World'] a-b Hello dlr"},
		{"fstring", `x = 1.5; n = 1234567; print(f"{x:.2f} {n:,} {'a'!r} {x * 2}")`, "1.50 1,234,567 'a' 3.0"},
		{"fstring nested quotes", `d = {"k": 3}; print(f"v={d['k']}")`, "v=3"},
		{"list comp", "print([x * x for x in range(5) if x % 2 == 0])", "[0, 4, 16]"},
		{"dict comp", `print({k: v for k, v in [("a", 1), ("b", 2)]})`, "{'a': 1, 'b': 2}"},
		{"genexp in call", "print(sum(x for x in [1, 2, 3]), any(x > 2 for x in [1, 3]))", "6 True"},
		{"for else", "for i in range(3):\n    pass\nelse:\n    print('done', i)", "done 2"},
		{"while break", "i = 0\nwhile True:\n    i += 1\n    if i == 4:\n        break\nprint(i)", "4"},
		{"elif", "x = 5\nif x < 3:\n    print('a')\nelif x < 10:\n    print('b')\nelse:\n    print('c')", "b"},
		{"tuple unpack", "a, b = 1, 2\na, b = b, a\nprint(a, b)", "2 1"},
		{"dict ops", `d = {}
d["x"] = 1
d.update({"y": 2})
print(d.get("x"), d.get("z", 0), list(d.keys()), len(d), "y" in d)`, "1 0 ['x', 'y'] 2 True"},
		{"list ops", "l = [3, 1, 2]\nl.append(0)\nl.sort()\nprint(l, l.pop(), l, sorted([2, 1], reverse=True))", "[0, 1, 2] 3 [0, 1, 2] [2, 1]"},
		{"class", "class P(BaseModel):\n    name: str\n    age: int\np = P(name='a', age=3)\nprint(p.name, p.age, p)", "a 3 P(name='a', age=3)"},
		{"round half even", "print(round(2.5), round(3.5), round(1.005, 2), round(7, -1))", "2 4 1.0 10"},
		{"min max", "print(min([3, 1, 2]), max(1, 5, 2), min([], default=9))", "1 5 9"},
		{"conditional expr", "x = 3\nprint('big' if x > 2 else 'small')", "big"},
		{"chained compare", "print(1 < 2 < 3, 1 < 3 < 2)", "True False"},
		{"str format", `print("{} and {name}".format(1, name="b"))`, "1 and b"},
		{"imports allowed", "from pydantic import BaseModel\nfrom typing import Optional\nprint('ok')", "ok"},
		{"int conversions", `print(int("42"), int(3.9), float("1.25"), int("ff", 16))`, "42 3 1.25 255"},
		{"enumerate zip", `print(list(enumerate(["a"], start=1)), list(zip([1, 2], "ab")))`, "[(1, 'a')] [(1, 'a'), (2, 'b')]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, err := run(t, Config{}, tc.src)
			if err != nil {
				t.Fatalf("exec: %v", err)
			}
			if got := printed(in); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRejectedSyntax(t *testing.T) {
	for _, src := range []string{
		"def f():\n    pass",
		"import os",
		"f = lambda x: x",
		"x.__class__",
		"__import__('os')",
		"try:\n    pass\nexcept:\n    pass",
		"exec('1')",
		"class A(Exception):\n    x: int",
		"x = 1\nx.y = 2",
		"with open('f') as f:\n    pass",
		"raise ValueError()",
		"{1, 2}",
	} {
		if _, err := Parse(src); err == nil {
			// Some constructs parse but must fail at run time.
			if _, rerr := run(t, Config{}, src); rerr == nil {
				t.Errorf("%q was accepted", src)
			}
		}
	}
}

func TestLimits(t *testing.T) {
	_, err := run(t, Config{MaxSteps: 10_000}, "while True:\n    pass")
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "LimitError" {
		t.Fatalf("infinite loop: %v", err)
	}
	for _, src := range []string{"x = 2 ** 100000", "x = 'a' * (1 << 30)", "x = list(range(10 ** 9))", "x = 1e99999"} {
		if _, err := run(t, Config{}, src); err == nil {
			t.Errorf("%q was accepted", src)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	in, _ := NewInterp(Config{})
	if err := in.Exec(ctx, "while True:\n    pass"); err == nil {
		t.Fatal("canceled context did not stop the program")
	}
}

func TestErrorLineAndNames(t *testing.T) {
	in, err := run(t, Config{}, "x = 1\ny = x + 1\nz = undefined_name")
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "NameError" || pe.Line != 3 {
		t.Fatalf("got %v", err)
	}
	if got := strings.Join(in.GlobalNames(), ","); got != "x,y" {
		t.Fatalf("globals %s", got)
	}
	// Globals persist, so a repair program continues.
	if err := in.Exec(context.Background(), "z = y * 10\nprint(z)"); err != nil {
		t.Fatal(err)
	}
	if printed(in) != "20" {
		t.Fatalf("printed %q", printed(in))
	}
}
