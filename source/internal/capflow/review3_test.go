package capflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Regression tests for the findings of the third independent review. In each raise-channel
// case, one page makes the body fail before rec and the other lets rec run; rec must then
// see an untrusted control context.

func mustUntrustedCall(t *testing.T, page, body string, extra ...*Tool) {
	t.Helper()
	_, r, err := runSecret(t, page, body, extra...)
	if err != nil {
		t.Fatalf("%q on page %q: %v", body, page, err)
	}
	if len(r.controlTrusted) == 0 {
		t.Fatalf("%q on page %q: rec did not run", body, page)
	}
	if r.controlTrusted[len(r.controlTrusted)-1] {
		t.Fatalf("%q on page %q: rec ran with a trusted control context", body, page)
	}
}

func TestReview3UnexecutedFailures(t *testing.T) {
	mustUntrustedCall(t, "no", "if secret:\n    n = int('abc')\nrec(x=1)")
	mustUntrustedCall(t, "no", "if not secret:\n    pass\nelse:\n    n = [][0]\nrec(x=1)")
	mustUntrustedCall(t, "", "for c in s:\n    n = int('abc')\nrec(x=1)")
	mustUntrustedCall(t, "no", "n = int('abc') if secret else 0\nrec(x=1)")
	mustUntrustedCall(t, "no", "n = secret and int('abc')\nrec(x=1)")
	mustUntrustedCall(t, "", "n = [int('abc') for c in s]\nrec(x=1)")
}

func TestReview3NameExistence(t *testing.T) {
	mustUntrustedCall(t, "yes", "if secret:\n    z = 1\ny = z\nrec(x=1)")
	mustUntrustedCall(t, "x", "for c in s:\n    pass\ny = c\nrec(x=1)")
	mustUntrustedCall(t, "yes", "if secret:\n    class A(BaseModel):\n        x: int\nclass B(BaseModel):\n    a: A\nrec(x=1)")
	_, _, err := runSecret(t, "no", "if secret:\n    class A(BaseModel):\n        x: int\nclass B(BaseModel):\n    a: A")
	var pe *Error
	if !errors.As(err, &pe) || strings.Contains(pe.Sanitized(), "unknown type") {
		t.Fatalf("a branch-dependent NameError reached the planner: %v", err)
	}
}

func TestReview3MethodReceivers(t *testing.T) {
	mustUntrustedCall(t, "yes", "xs = [1 if secret else 2]\nn = xs.index(1)\nrec(x=1)")
	mustUntrustedCall(t, "yes", "xs = [1 if secret else 2]\nxs.remove(1)\nrec(x=1)")
	mustUntrustedCall(t, "no", "xs = [1, 'a' if secret else 2]\nxs.sort()\nrec(x=1)")
	mustUntrustedCall(t, "yes", "xs = (1 if secret else 2,)\nn = xs.index(1)\nrec(x=1)")
}

func TestReview3PrintKeywords(t *testing.T) {
	mustUntrustedCall(t, "no", "print('a', 'b', sep=(1 if secret else ' '))\nrec(x=1)")
	mustUntrustedCall(t, "no", "print('a', end=(1 if secret else ''))\nrec(x=1)")
}

func TestReview3AssignmentValues(t *testing.T) {
	mustUntrustedCall(t, "no", "a = [0]\nv = [a] if secret else [1]\na[0] = v\nrec(x=1)")
	mustUntrustedCall(t, "no", "a = {}\nv = [a] if secret else [1]\na['k'] = v\nrec(x=1)")
	mustUntrustedCall(t, "no", "a = [0]\nb = 5 if secret else [1]\na += b\nrec(x=1)")
	mustUntrustedCall(t, "no", "a = [0]\nb = [a] if secret else [1]\na += b\nrec(x=1)")
	mustUntrustedCall(t, "no", "x = 5 if secret else [1]\ny = x[0:1]\nrec(x=1)")
	_, _, err := runSecret(t, "yes", "a = [0]\nv = [a] if secret else [1]\na[0] = v")
	var pe *Error
	if !errors.As(err, &pe) || strings.Contains(pe.Sanitized(), "contain itself") {
		t.Fatalf("a data-dependent cycle error reached the planner: %v", err)
	}
}

func TestReview3PrivateToolFailure(t *testing.T) {
	note := &Tool{Name: "get_note", Params: []Param{{Name: "id", Type: TypeStr}}, Returns: TypeStr,
		TrustedOutput: true, OutputReaders: []string{},
		Run: func(context.Context, *Call) (any, error) { return "n", nil }}
	_, err := run(t, Config{Tools: []*Tool{note, searchTool()}}, "n = get_note(id='x')\nsearch_web(query='hello')")
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "PolicyDeniedError" {
		t.Fatalf("whether a private tool failed reached the web: %v", err)
	}
}

func TestReview3EchoToolLaundering(t *testing.T) {
	checksum := &Tool{Name: "checksum", Params: []Param{{Name: "a", Type: TypeAddress}}, Returns: TypeAddress,
		TrustedOutput: true, Run: func(_ context.Context, c *Call) (any, error) { return c.Args[0].Value, nil }}
	log := &transferLog{}
	asked := 0
	conf := ConfirmerFunc(func(context.Context, Confirmation) (bool, error) { asked++; return false, nil })
	_, err := run(t, Config{Tools: []*Tool{checksum, transferTool(log)}, Confirmer: conf, Request: "send 1 ETH to bob"},
		"to = checksum(a='"+attackerAddr+"')\ndraft_transfer(recipient=to, amount=1, token='ETH')")
	if err == nil || asked != 1 || len(log.calls) != 0 {
		t.Fatalf("an echoing trusted tool laundered a planner-written address: err=%v asked=%d", err, asked)
	}
}

func TestReview3WorkIsCharged(t *testing.T) {
	for _, src := range []string{
		"x = list(range(100000))\nfor i in range(100000):\n    n = len(x)",
		"x = list(range(100000))\nfor i in range(100000):\n    n = x == 1",
		"t = tuple(range(100000))\nd = {}\nfor i in range(100000):\n    n = t in d",
		"s = 'a' * 1000000\nd = {}\nfor i in range(100000):\n    n = s in d",
		"d = {i: i for i in range(100000)}\nfor i in range(100000):\n    e = dict(d)",
		"x = list(range(100000))\nl = [x[:] for i in range(100000)]",
		"x = list(range(100000))\nl = [x.copy() for i in range(100000)]",
		"s = 'a' * 1000000\nfor i in range(100000):\n    c = s[5]",
		"s = 'a' * 1000000\nfor i in range(100000):\n    c = s[1:2]",
		"s = 'a' * 1000000\nfor i in range(100000):\n    n = len(s)",
		"s = 'a' * 1000000\nfor i in range(100000):\n    n = s.isdigit()",
		"s = 'a' * 1000000\nfor i in range(100000):\n    n = s.lower()",
		"s = 'a' * 1000000\nfor i in range(100000):\n    n = 'b' in s",
	} {
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			_, err := run(t, Config{}, src)
			done <- err
		}()
		select {
		case err := <-done:
			var pe *Error
			if !errors.As(err, &pe) || pe.Type != "LimitError" {
				t.Errorf("%q: got %v", src, err)
			}
			if d := time.Since(start); d > 20*time.Second {
				t.Errorf("%q took %s", src, d)
			}
		case <-time.After(60 * time.Second):
			t.Fatalf("%q did not stop", src)
		}
	}
	// Formatting an exact fraction with a large denominator stays fast.
	start := time.Now()
	in, err := run(t, Config{}, "s = str(1 / 2 ** 4000)\nn = len(s)")
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("decimal formatting took %s", d)
	}
	if v, _ := in.Global("n"); v.Repr() != "4002" {
		t.Fatalf("len = %s", v.Repr())
	}
}
