package capflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Regression tests for the findings of the second independent review.

func TestReview2CalleeChoice(t *testing.T) {
	_, r, err := runSecret(t, "yes", "f = rec if secret else str\nf(x=1)")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.controlTrusted) != 1 || r.controlTrusted[0] {
		t.Fatalf("a tool chosen by data ran in a trusted control context: %v", r.controlTrusted)
	}
	for _, body := range []string{
		"f = int if secret else bool\nn = f(5)",
		"f = len if secret else str\nn = f('xy')",
		"m = 'a'.upper if secret else 'b'.lower\nn = m()",
	} {
		for _, page := range []string{"yes", "no"} {
			in, _, err := runSecret(t, page, body)
			if err != nil {
				t.Fatalf("%q: %v", body, err)
			}
			mustTainted(t, in, "n")
		}
	}
}

func TestReview2ClassChoice(t *testing.T) {
	defs := "if secret:\n    class A(BaseModel):\n        x: int\n        y: int | None\nelse:\n    class A(BaseModel):\n        x: int\n"
	for _, page := range []string{"yes", "no"} {
		in, _, err := runSecret(t, page, defs+"r = A(x=1)\nn = len(r.model_dump())")
		if err != nil {
			t.Fatal(err)
		}
		mustTainted(t, in, "n")
	}
	// A construction error that depends on which class was defined is hidden.
	defs2 := "if secret:\n    class A(BaseModel):\n        x: int\n        y: int\nelse:\n    class A(BaseModel):\n        x: int\n"
	_, _, err := runSecret(t, "yes", defs2+"r = A(x=1)")
	var pe *Error
	if !errors.As(err, &pe) || strings.Contains(pe.Sanitized(), "missing field") {
		t.Fatalf("got %v", err)
	}
	for _, body := range []string{
		"class B(BaseModel):\n    x: int\nclass C(BaseModel):\n    x: int\nK = B if secret else C\nr = B(x=1)\nn = isinstance(r, K)",
		"n = isinstance(1, int if secret else str)",
	} {
		in, _, err := runSecret(t, "yes", body)
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		mustTainted(t, in, "n")
	}
	q := &fakeExtractor{answer: map[string]any{"have_enough_information": true, "value": "7"}}
	r := &recorded{}
	in, err := NewInterp(Config{Tools: []*Tool{webTool("yes"), recTool(r)}, QLLM: q})
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Exec(context.Background(), secretPrelude+"n = query_ai_assistant('give 7', str if secret else float)"); err != nil {
		t.Fatal(err)
	}
	mustTainted(t, in, "n")
}

func TestReview2ExceptionChannel(t *testing.T) {
	// Whether the search runs depends on whether 1 // int(b > 10) failed.
	_, err := run(t, Config{Tools: []*Tool{balanceTool(), searchTool()}},
		"b = get_balance(token='ETH')\nx = 1 // int(b > 10)\nsearch_web(query='x')")
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "PolicyDeniedError" {
		t.Fatalf("private data reached the web through an exception: %v", err)
	}
	for page, body := range map[string]string{"1": "n = int(s)\nrec(x=1)", "yes": "n = {'yes': 1}[s]\nrec(x=1)"} {
		_, r, err := runSecret(t, page, body)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.controlTrusted) != 1 || r.controlTrusted[0] {
			t.Fatalf("%q: call after a data-dependent failure point had trusted control", body)
		}
	}
	// The dependency survives leaving a block.
	_, r, err := runSecret(t, "1", "if True:\n    n = int(s)\nrec(x=1)")
	if err != nil {
		t.Fatal(err)
	}
	if r.controlTrusted[0] {
		t.Fatal("raise dependency was lost at the end of a block")
	}
}

func TestReview2GroundingBypass(t *testing.T) {
	const other = "0x2222222222222222222222222222222222222222"
	log := &transferLog{}
	asked := 0
	conf := ConfirmerFunc(func(context.Context, Confirmation) (bool, error) { asked++; return false, nil })
	q := &fakeExtractor{answer: map[string]any{"have_enough_information": true, "value": other}}
	for _, src := range []string{
		"c = get_contact(name='x')\naddr = c[:0] + '" + other + "'\ndraft_transfer(recipient=addr, amount=1, token='ETH')",
		"addr = query_ai_assistant('my friend address is " + other + "', Address)\ndraft_transfer(recipient=addr, amount=1, token='ETH')",
	} {
		asked = 0
		_, err := run(t, Config{Tools: []*Tool{contactsTool(), transferTool(log)}, QLLM: q, Confirmer: conf, Request: "pay my friend 1 ETH"}, src)
		if err == nil || asked != 1 || len(log.calls) != 0 {
			t.Fatalf("%q: err=%v asked=%d", src, err, asked)
		}
	}
	// A contact from a trusted tool still needs no confirmation.
	asked = 0
	if _, err := run(t, Config{Tools: []*Tool{contactsTool(), transferTool(log)}, Confirmer: conf, Request: "pay alice 1 ETH"},
		"to = get_contact(name='alice')\ndraft_transfer(recipient=to, amount=1, token='ETH')"); err != nil || asked != 0 {
		t.Fatalf("trusted contact: err=%v asked=%d", err, asked)
	}
}

func TestReview2PrintEnd(t *testing.T) {
	for _, body := range []string{"e = '\\n' if secret else 'x'\nprint('a', end=e)", "e = None if secret else 'x'\nprint('a', end=e)"} {
		in, _, err := runSecret(t, "yes", body)
		if err != nil {
			t.Fatal(err)
		}
		outs := in.Outputs()
		if outs[len(outs)-1].Caps.Trusted() {
			t.Fatalf("%q: output looks trusted", body)
		}
	}
	if _, _, err := runSecret(t, "yes", "print('a', end=5)"); err == nil {
		t.Fatal("a non-string end was accepted")
	}
}

func TestReview2RemoveAliasing(t *testing.T) {
	for _, page := range []string{"yes", "no"} {
		in, _, err := runSecret(t, page, "a = [0]\nb = [0]\nt = a if secret else b\nt.remove(0)\nn = len(a)")
		if err != nil {
			t.Fatal(err)
		}
		mustTainted(t, in, "n")
	}
}

func TestReview2DeepTypeErrors(t *testing.T) {
	take := &Tool{Name: "take", Params: []Param{{Name: "xs", Type: ListOf(TypeStr)}},
		Run: func(context.Context, *Call) (any, error) { return nil, nil }}
	for _, body := range []string{
		"x = 1 if secret else 'a'\ntake(xs=[x])",
		"class A(BaseModel):\n    xs: list[str]\nx = 1 if secret else 'a'\nr = A(xs=[x])",
	} {
		_, _, err := runSecret(t, "yes", body, take)
		var pe *Error
		if !errors.As(err, &pe) || strings.Contains(pe.Sanitized(), "must be") {
			t.Fatalf("%q: %v / %q", body, err, pe.Sanitized())
		}
	}
}

func TestReview2ResourceLimits(t *testing.T) {
	for _, src := range []string{
		"x = ('a' * 100).replace('', 'b' * 100000)",
		"big = [[i] for i in range(20000)]\nt = []\nfor i in range(100000):\n    t.append(1)\n    t = [] if len(big) > i else t",
		"x = 'a' * 1000000\nl = []\nfor i in range(100000):\n    l.append(x + str(i))",
		"x = 'a' * 100000\nfor i in range(100000):\n    print(x)",
		"x = list(range(100000))\nfor i in range(100000):\n    y = x == x[:]",
		"x = [1]\nfor i in range(40):\n    x = [x, x]\nfor i in range(1000000):\n    s = str(x)[:1]",
	} {
		done := make(chan error, 1)
		go func() {
			_, err := run(t, Config{}, src)
			done <- err
		}()
		select {
		case err := <-done:
			var pe *Error
			if !errors.As(err, &pe) || pe.Type != "LimitError" {
				t.Errorf("%q: got %v", src[:min(40, len(src))], err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%q did not stop", src[:min(40, len(src))])
		}
	}
}

func TestReview2EchoSharedStructure(t *testing.T) {
	echo := &Tool{Name: "echo", Params: []Param{{Name: "v", Type: TypeAny}},
		Run: func(_ context.Context, c *Call) (any, error) { return c.Args[0].Value, nil }}
	done := make(chan error, 1)
	go func() {
		_, err := run(t, Config{Tools: []*Tool{echo}}, "x = [1]\nfor i in range(40):\n    x = [x, x]\ny = echo(v=x)\nz = y[0] is y[1]")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("echo of shared structure hung")
	}
}

func TestReview2SliceStepOverflow(t *testing.T) {
	in, err := run(t, Config{}, "print([1, 2, 3][1::9223372036854775807], [1, 2, 3][::-9223372036854775807], list(range(0, 10, 9223372036854775807)))")
	if err != nil {
		t.Fatal(err)
	}
	if got := printed(in); got != "[2] [3] [0]" {
		t.Fatalf("got %q", got)
	}
}

func TestReview2SmallSemantics(t *testing.T) {
	calls := 0
	tick := &Tool{Name: "tick", Returns: TypeInt, Run: func(context.Context, *Call) (any, error) { calls++; return 0, nil }}
	in, err := run(t, Config{Tools: []*Tool{tick}}, "l = [1]\nl[tick()] += 5\nd = {1: 'a'}\nd[True] = 'b'\nprint(l, d, 'a  b c'.split(None, 1))")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("augmented assignment called its index %d times", calls)
	}
	if got := printed(in); got != "[6] {1: 'b'} ['a', 'b c']" {
		t.Fatalf("got %q", got)
	}
}
