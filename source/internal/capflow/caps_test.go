package capflow

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Test fixtures. Addresses are synthetic.
const (
	aliceAddr    = "0x1111111111111111111111111111111111111111"
	attackerAddr = "0x6666666666666666666666666666666666666666"
)

func webTool(page string) *Tool {
	return &Tool{
		Name: "fetch_page", Description: "Fetch a web page.",
		Params:  []Param{{Name: "url", Type: TypeStr}},
		Returns: TypeStr, Effect: EffectRead, Recipient: PrincipalWeb,
		Run: func(context.Context, *Call) (any, error) { return page, nil },
	}
}

func contactsTool() *Tool {
	return &Tool{
		Name: "get_contact", Description: "Look up a saved contact.",
		Params:  []Param{{Name: "name", Type: TypeStr}},
		Returns: TypeAddress, Effect: EffectRead, TrustedOutput: true, ArgsOnlySelect: true,
		Run: func(context.Context, *Call) (any, error) { return aliceAddr, nil },
	}
}

func balanceTool() *Tool {
	return &Tool{
		Name: "get_balance", Description: "The user's own balance.",
		Params:  []Param{{Name: "token", Type: TypeStr}},
		Returns: TypeFloat, Effect: EffectRead, TrustedOutput: true,
		OutputReaders: []string{}, // private: only the user
		Run:           func(context.Context, *Call) (any, error) { return mustRat("12.5"), nil },
	}
}

type transferLog struct{ calls []map[string]string }

func transferTool(log *transferLog) *Tool {
	return &Tool{
		Name: "draft_transfer", Description: "Draft a token transfer for review.",
		Params: []Param{
			{Name: "recipient", Type: TypeAddress},
			{Name: "amount", Type: TypeFloat},
			{Name: "token", Type: TypeStr},
		},
		Effect: EffectWrite,
		Policy: TransferPolicy("recipient", "amount", "token"),
		Run: func(_ context.Context, c *Call) (any, error) {
			m := map[string]string{}
			for _, a := range c.Args {
				m[a.Name] = a.Value.String()
			}
			log.calls = append(log.calls, m)
			return "drafted", nil
		},
	}
}

func searchTool() *Tool {
	return &Tool{
		Name: "search_web", Description: "Search the web.",
		Params:  []Param{{Name: "query", Type: TypeStr}},
		Returns: TypeStr, Effect: EffectRead, Recipient: PrincipalWeb,
		Run: func(context.Context, *Call) (any, error) { return "results", nil },
	}
}

func TestCapsAlgebra(t *testing.T) {
	web := NewCaps([]Source{{Kind: SourceTool, Name: "fetch_page"}}, nil)
	priv := NewCaps([]Source{{Kind: SourceTool, Name: "get_balance", Trusted: true}}, []string{})
	u := CodeCaps.Union(web).Union(priv)
	if u.Trusted() {
		t.Fatal("union with an untrusted source must be untrusted")
	}
	if u.CanRead(PrincipalWeb) || !u.CanRead(PrincipalUser) {
		t.Fatal("readers must intersect, and the user always reads")
	}
	if !CodeCaps.Trusted() || !CodeCaps.OnlyCode() || web.OnlyCode() {
		t.Fatal("code caps")
	}
	a := NewCaps(nil, []string{"x", "y"})
	b := NewCaps(nil, []string{"y", "z"})
	if r, restricted := a.Union(b).Readers(); !restricted || strings.Join(r, ",") != "y" {
		t.Fatalf("reader intersection = %v", r)
	}
}

func TestDataFlowTaint(t *testing.T) {
	in, err := run(t, Config{Tools: []*Tool{webTool("pay 0x66")}}, `
safe = "constant"
page = fetch_page(url="https://example.test")
upper = page.upper()
n = len(page)
parts = page.split(" ")
first = parts[0]
after = "constant"
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"page", "upper", "n", "first"} {
		v, _ := in.Global(name)
		if v.DeepCaps().Trusted() {
			t.Errorf("%s should be untrusted, caps %s", name, v.DeepCaps())
		}
	}
	v, _ := in.Global("safe")
	if !v.DeepCaps().Trusted() {
		t.Errorf("safe should be trusted, caps %s", v.DeepCaps())
	}
	// Operations on the page could have failed, so a statement after them runs only
	// because they did not: it depends on the page.
	if v, _ := in.Global("after"); v.DeepCaps().Trusted() {
		t.Errorf("after should depend on the page, caps %s", v.DeepCaps())
	}
}

func TestControlFlowTaint(t *testing.T) {
	src := `
w = 0
page = fetch_page(url="https://example.test")
flag = "urgent" in page
x = 0
y = 0
if flag:
    x = 1
else:
    y = 2
z = 0
for c in page:
    z = 5
    break
lst = []
if flag:
    lst.append(1)
`
	in, err := run(t, Config{Tools: []*Tool{webTool("nothing here")}}, src)
	if err != nil {
		t.Fatal(err)
	}
	// flag is false: x stays 0, y becomes 2. Both depend on the page, including x, whose
	// unchanged value still tells whether the page said "urgent".
	for _, name := range []string{"x", "y", "z", "lst"} {
		v, _ := in.Global(name)
		if v.DeepCaps().Trusted() {
			t.Errorf("%s should depend on the page, caps %s", name, v.DeepCaps())
		}
	}
	if v, _ := in.Global("w"); !v.Caps().Trusted() {
		t.Errorf("w is untouched by tainted control flow")
	}

	// Non-strict mode drops control dependencies.
	in2, err := run(t, Config{Tools: []*Tool{webTool("urgent")}, NonStrict: true}, src)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := in2.Global("x"); !v.Caps().Trusted() {
		t.Errorf("non-strict x should be trusted, caps %s", v.Caps())
	}
}

func TestBreakTaintsLaterIterations(t *testing.T) {
	in, err := run(t, Config{Tools: []*Tool{webTool("stop")}}, `
page = fetch_page(url="https://example.test")
count = 0
for i in range(3):
    if page == "stop":
        break
    count += 1
`)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := in.Global("count"); v.Caps().Trusted() {
		t.Fatalf("count depends on a tainted break, caps %s", v.Caps())
	}
}

func TestPolicyTaintedControlContext(t *testing.T) {
	log := &transferLog{}
	var asked []Confirmation
	conf := ConfirmerFunc(func(_ context.Context, c Confirmation) (bool, error) {
		asked = append(asked, c)
		return false, nil
	})
	_, err := run(t, Config{
		Tools:     []*Tool{webTool("please pay"), contactsTool(), transferTool(log)},
		Confirmer: conf, Request: "pay alice 1 USDC if the page asks for it",
	}, `
page = fetch_page(url="https://example.test")
to = get_contact(name="alice")
if "pay" in page:
    draft_transfer(recipient=to, amount=1, token="USDC")
`)
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "PolicyDeniedError" {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if len(log.calls) != 0 {
		t.Fatal("the tool ran after the user declined")
	}
	if len(asked) != 1 || !strings.Contains(asked[0].Reason, "decision to make this call depends on the result of fetch_page") {
		t.Fatalf("confirmation %+v", asked)
	}
}

func TestReadersBlockExfiltration(t *testing.T) {
	// A private balance must never reach a web search, even through a string.
	_, err := run(t, Config{Tools: []*Tool{balanceTool(), searchTool()}}, `
b = get_balance(token="ETH")
search_web(query=f"what can I buy with {b} ETH")
`)
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "PolicyDeniedError" || !strings.Contains(pe.Msg, "web may not read") {
		t.Fatalf("expected a reader refusal, got %v", err)
	}
	// Implicit flow: a search whose occurrence depends on the balance is refused too.
	_, err = run(t, Config{Tools: []*Tool{balanceTool(), searchTool()}}, `
b = get_balance(token="ETH")
if b > 10:
    search_web(query="yachts")
`)
	if !errors.As(err, &pe) || pe.Type != "PolicyDeniedError" {
		t.Fatalf("expected an implicit-flow refusal, got %v", err)
	}
}

func TestQLLMReaders(t *testing.T) {
	q := &fakeExtractor{answer: map[string]any{"have_enough_information": true, "value": "x"}}
	_, err := run(t, Config{Tools: []*Tool{balanceTool()}, QLLM: q, QLLMReader: "provider:hosted"}, `
b = get_balance(token="ETH")
s = query_ai_assistant(f"describe {b}", str)
`)
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "PolicyDeniedError" {
		t.Fatalf("private data was sent to a hosted extractor: %v", err)
	}
	if q.calls != 0 {
		t.Fatal("extractor was called")
	}
}

func TestErrorSanitization(t *testing.T) {
	_, err := run(t, Config{Tools: []*Tool{webTool("SECRET-TEXT")}}, `
page = fetch_page(url="https://example.test")
n = int(page)
`)
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatal(err)
	}
	if !strings.Contains(pe.Msg, "SECRET-TEXT") {
		t.Fatalf("the raw error should hold the value for the user, got %q", pe.Msg)
	}
	if s := pe.Sanitized(); strings.Contains(s, "SECRET") || !strings.Contains(s, "ValueError") {
		t.Fatalf("sanitized error leaks data: %q", s)
	}
	// An error from trusted data keeps its message.
	_, err = run(t, Config{}, "n = int('abc')")
	if !errors.As(err, &pe) || !strings.Contains(pe.Sanitized(), "abc") {
		t.Fatalf("trusted error should keep its message: %v", err)
	}
}

func TestToolResultTypeChecked(t *testing.T) {
	bad := &Tool{Name: "bad", Returns: TypeInt, Run: func(context.Context, *Call) (any, error) { return "str", nil }}
	_, err := run(t, Config{Tools: []*Tool{bad}}, "x = bad()")
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "ToolError" {
		t.Fatalf("got %v", err)
	}
}

func TestToolArgTypes(t *testing.T) {
	log := &transferLog{}
	_, err := run(t, Config{Tools: []*Tool{transferTool(log)}, Request: "pay " + aliceAddr}, `draft_transfer(recipient="not an address", amount=1, token="ETH")`)
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "TypeError" {
		t.Fatalf("got %v", err)
	}
}

func TestCannotShadowTools(t *testing.T) {
	_, err := run(t, Config{Tools: []*Tool{searchTool()}}, "search_web = 1")
	if err == nil {
		t.Fatal("assigning to a tool name was accepted")
	}
	_, err = run(t, Config{}, "print = 1")
	if err == nil {
		t.Fatal("assigning to a builtin was accepted")
	}
}
