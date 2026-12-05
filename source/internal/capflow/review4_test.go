package capflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Regression tests for the findings of the fourth independent review.

// within runs src and fails the test if it takes longer than d.
func within(t *testing.T, d time.Duration, cfg Config, src string) (*Interp, error) {
	t.Helper()
	type res struct {
		in  *Interp
		err error
	}
	done := make(chan res, 1)
	go func() {
		in, err := NewInterp(cfg)
		if err != nil {
			done <- res{nil, err}
			return
		}
		done <- res{in, in.Exec(context.Background(), src)}
	}()
	select {
	case r := <-done:
		return r.in, r.err
	case <-time.After(d):
		t.Fatalf("%q did not finish within %s", src[:min(60, len(src))], d)
	}
	return nil, nil
}

func TestReview4EmptyRepeat(t *testing.T) {
	in, err := within(t, 5*time.Second, Config{}, "a = [] * (2 ** 62)\nb = () * (2 ** 62)\nc = (2 ** 62) * []\nprint(a, b, c, [1] * 0)")
	if err != nil {
		t.Fatal(err)
	}
	if got := printed(in); got != "[] () [] []" {
		t.Fatalf("got %q", got)
	}
}

func TestReview4SchemaSize(t *testing.T) {
	var b strings.Builder
	fields := func(typ string) {
		for f := 0; f < 10; f++ {
			fmt.Fprintf(&b, "    f%d: %s\n", f, typ)
		}
	}
	b.WriteString("class C0(BaseModel):\n")
	fields("int")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&b, "class C%d(BaseModel):\n", i)
		fields(fmt.Sprintf("C%d", i-1))
	}
	b.WriteString("v = query_ai_assistant('hi', C6)\n")
	q := &fakeExtractor{answer: map[string]any{"have_enough_information": true}}
	_, err := within(t, 5*time.Second, Config{QLLM: q}, b.String())
	var pe *Error
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "too large") || q.calls != 0 {
		t.Fatalf("got %v, extractor calls %d", err, q.calls)
	}
	big := &Class{Name: "Big"}
	for i := 0; i < 2001; i++ {
		big.Fields = append(big.Fields, Field{Name: fmt.Sprintf("f%d", i), Type: TypeInt})
	}
	if _, err := big.OutputSchema(); err == nil {
		t.Fatal("OutputSchema built an oversized schema")
	}
}

func TestReview4PrintTotal(t *testing.T) {
	args := strings.TrimSuffix(strings.Repeat("s, ", 300), ", ")
	for _, src := range []string{
		"s = 'a' * 1000000\nprint(" + args + ")",
		"s = 'a' * 1000000\nprint(" + strings.Repeat("1, ", 300) + "1, sep=s)",
	} {
		_, err := within(t, 5*time.Second, Config{}, src)
		var pe *Error
		if !errors.As(err, &pe) || pe.Type != "LimitError" {
			t.Fatalf("got %v", err)
		}
	}
}

func TestReview4FormatIsCharged(t *testing.T) {
	for _, src := range []string{
		"x = 1 / 3 ** 4000\nt = '{0:.0f}' * 140000\nwhile True:\n    s = t.format(x)",
		"t = '{0}' * 300000\nwhile True:\n    s = t.format(1)",
	} {
		_, err := within(t, 30*time.Second, Config{}, src)
		var pe *Error
		if !errors.As(err, &pe) || pe.Type != "LimitError" {
			t.Fatalf("got %v", err)
		}
	}
}

func TestReview4UnrunCodeIsNotRewalked(t *testing.T) {
	big := strings.TrimSuffix(strings.Repeat("i + ", 9000), " + ")
	for _, src := range []string{
		"i = 0\nwhile i < 1000000:\n    i = i + 1\n    if i < 0:\n        a = " + big,
		"i = 0\nwhile i < 1000000:\n    i = i + 1\n    b = 0 if i > 0 else " + big,
		"i = 0\nwhile i < 1000000:\n    i = i + 1\n    c = [" + big + " for z in []]",
	} {
		start := time.Now()
		_, err := within(t, 60*time.Second, Config{}, src)
		var pe *Error
		if err != nil && (!errors.As(err, &pe) || pe.Type != "LimitError") {
			t.Fatalf("got %v", err)
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Fatalf("took %s", d)
		}
	}
}

func TestReview4AddressAssembledFromTrustedPieces(t *testing.T) {
	log := &transferLog{}
	asked := 0
	conf := ConfirmerFunc(func(context.Context, Confirmation) (bool, error) { asked++; return false, nil })
	src := `c = get_contact(name='alice')
addr = c.strip(c)
for ch in '0x1010101010101010101010101010101010101010':
    for a in c:
        if a == ch:
            addr = addr + a
            break
draft_transfer(recipient=addr, amount=1, token='ETH')`
	_, err := run(t, Config{Tools: []*Tool{contactsTool(), transferTool(log)}, Confirmer: conf, Request: "pay my friend 1 ETH"}, src)
	if err == nil || asked != 1 || len(log.calls) != 0 {
		t.Fatalf("an address built by the program passed without confirmation: err=%v asked=%d", err, asked)
	}
}

func TestReview4ConfirmationEscapesInvisibleText(t *testing.T) {
	rlo, zwsp, bs := string(rune(0x202e)), string(rune(0x200b)), string(rune(0x5c))
	var shown []Confirmation
	conf := ConfirmerFunc(func(_ context.Context, c Confirmation) (bool, error) { shown = append(shown, c); return false, nil })
	log := &transferLog{}
	_, _ = run(t, Config{Tools: []*Tool{webTool("USDC" + rlo + zwsp + "0001"), transferTool(log)}, Confirmer: conf, Request: "pay " + aliceAddr},
		"s = fetch_page(url='https://example.test')\ndraft_transfer(recipient='"+aliceAddr+"', amount=1, token=s)")
	if len(shown) != 1 {
		t.Fatalf("confirmations: %d", len(shown))
	}
	d := shown[0].Args[2].Display
	if strings.Contains(d, rlo) || strings.Contains(d, zwsp) || !strings.Contains(d, bs+"u202e") || !strings.Contains(d, bs+"u200b") {
		t.Fatalf("display %q", d)
	}
}

func TestReview4DecodeLimits(t *testing.T) {
	for _, ans := range []map[string]any{
		{"have_enough_information": true, "value": json.Number(strings.Repeat("9", 20001))},
	} {
		q := &fakeExtractor{answer: ans}
		if _, err := run(t, Config{QLLM: q}, "v = query_ai_assistant('x', int)"); err == nil {
			t.Fatal("an oversized integer was accepted")
		}
	}
	q := &fakeExtractor{answer: map[string]any{"have_enough_information": true, "value": strings.Repeat("a", 100000)}}
	if _, err := run(t, Config{QLLM: q}, "v = query_ai_assistant('x', str)"); err == nil {
		t.Fatal("an oversized string was accepted")
	}
	items := make([]any, 1000)
	for i := range items {
		items[i] = "x"
	}
	q = &fakeExtractor{answer: map[string]any{"have_enough_information": true, "xs": items}}
	if _, err := run(t, Config{QLLM: q}, "class L(BaseModel):\n    xs: list[str]\nv = query_ai_assistant('x', L)"); err == nil {
		t.Fatal("an oversized list was accepted")
	}
}

func TestReview4DecimalArguments(t *testing.T) {
	for _, src := range []string{"x = 'a b'.split(' ', 1.5)", "l = [1]\nl.insert(1.5, 2)"} {
		_, err := run(t, Config{}, src)
		var pe *Error
		if !errors.As(err, &pe) || pe.Type != "TypeError" {
			t.Fatalf("%q: got %v", src, err)
		}
	}
}

func TestReview4ChainedComparisonControl(t *testing.T) {
	untrusted := NewCaps([]Source{{Kind: SourceTool, Name: "page"}}, nil)
	for _, page := range []string{"yes", "no"} {
		in, err := NewInterp(Config{})
		if err != nil {
			t.Fatal(err)
		}
		// Inject an untrusted value directly, so no earlier raise masks the flow.
		in.globals["s"] = Str(page).WithCaps(untrusted)
		if err := in.Exec(context.Background(), "l = []\nz = s == 'yes' == l.append(1)\nn = len(l)"); err != nil {
			t.Fatal(err)
		}
		mustTainted(t, in, "n")
	}
}

func TestReview4AmountSign(t *testing.T) {
	log := &transferLog{}
	asked := 0
	conf := ConfirmerFunc(func(context.Context, Confirmation) (bool, error) { asked++; return true, nil })
	_, err := run(t, Config{Tools: []*Tool{transferTool(log)}, Confirmer: conf, Request: "send to " + aliceAddr},
		"draft_transfer(recipient='"+aliceAddr+"', amount=-1, token='ETH')")
	var pe *Error
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "positive") || asked != 0 || len(log.calls) != 0 {
		t.Fatalf("negative transfer: %v asked=%d", err, asked)
	}
	approve := &Tool{Name: "approve", Effect: EffectWrite,
		Params: []Param{{Name: "spender", Type: TypeAddress}, {Name: "amount", Type: TypeFloat}},
		Policy: ApprovePolicy("spender", "amount", ""),
		Run:    func(context.Context, *Call) (any, error) { return nil, nil }}
	_, err = run(t, Config{Tools: []*Tool{approve}, Confirmer: conf, Request: "approve " + aliceAddr},
		"approve(spender='"+aliceAddr+"', amount=-1)")
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "negative") {
		t.Fatalf("negative approval: %v", err)
	}
}

func TestReview4CyclicToolResults(t *testing.T) {
	cycList := &Tool{Name: "cyc", Run: func(context.Context, *Call) (any, error) {
		items := []Value{Int64(1)}
		l := List(items)
		l.list.items[0] = l
		return l, nil
	}}
	cycAny := &Tool{Name: "cyc_any", Run: func(context.Context, *Call) (any, error) {
		a := []any{nil}
		a[0] = a
		return a, nil
	}}
	for _, name := range []string{"cyc", "cyc_any"} {
		_, err := within(t, 5*time.Second, Config{Tools: []*Tool{cycList, cycAny}}, "x = "+name+"()\nprint(x)")
		var pe *Error
		if !errors.As(err, &pe) || pe.Type != "ToolError" {
			t.Fatalf("%s: got %v", name, err)
		}
	}
}

func TestReview4TabsAndMultilineFStrings(t *testing.T) {
	in, err := run(t, Config{}, "if True:\n\tx = 'a\tb'\nprint(x, len(x))\ny = 1\nprint(f\"\"\"{y\n+ 1}\"\"\")")
	if err != nil {
		t.Fatal(err)
	}
	if got := printed(in); got != "a\tb 3\n2" {
		t.Fatalf("got %q", got)
	}
}
