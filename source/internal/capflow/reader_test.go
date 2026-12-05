package capflow

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// partExtractor answers "not enough information" until a part holds the needle.
type partExtractor struct {
	needle  string
	queries []string
}

func (p *partExtractor) Extract(_ context.Context, q string, _ *Class) (map[string]any, error) {
	p.queries = append(p.queries, q)
	if strings.Contains(q, p.needle) {
		return map[string]any{HaveEnoughInfoField: true, "value": p.needle}, nil
	}
	return map[string]any{HaveEnoughInfoField: false, "value": ""}, nil
}

func TestReaderReadsDataInParts(t *testing.T) {
	page := strings.Repeat("filler line about fees\n", 600) + "the pool is NEEDLE-42\n" + strings.Repeat("more filler\n", 300)
	q := &partExtractor{needle: "NEEDLE-42"}
	in, err := run(t, Config{Tools: []*Tool{webTool(page)}, QLLM: q, ReaderMaxBytes: 4000}, `
page = fetch_page(url="https://example.test")
v = query_ai_assistant("Which pool is named?", str, data=page)`)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := in.Global("v")
	if s, _ := v.AsStr(); s != "NEEDLE-42" || v.DeepCaps().Trusted() {
		t.Fatalf("v=%v caps=%s", v, v.DeepCaps())
	}
	if len(q.queries) < 3 {
		t.Fatalf("expected the page to be read in several parts, got %d", len(q.queries))
	}
	for i, query := range q.queries {
		if len(query) > 4000 || !strings.HasPrefix(query, "Which pool is named?") || !strings.Contains(query, "part ") {
			t.Fatalf("part %d: %d bytes, starts %q", i, len(query), query[:min(40, len(query))])
		}
	}
	// Reading stops at the first part that answers.
	if !strings.Contains(q.queries[len(q.queries)-1], "NEEDLE-42") {
		t.Fatal("the last part read should be the one with the answer")
	}
}

func TestReaderNotEnoughInAnyPart(t *testing.T) {
	q := &partExtractor{needle: "absent"}
	_, err := run(t, Config{Tools: []*Tool{webTool(strings.Repeat("x ", 5000))}, QLLM: q, ReaderMaxBytes: 2000}, `
page = fetch_page(url="https://example.test")
v = query_ai_assistant("Find it", str, data=page)`)
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "NotEnoughInformationError" || len(q.queries) < 2 {
		t.Fatalf("got %v after %d parts", err, len(q.queries))
	}
}

func TestReaderLimitsForASmallModel(t *testing.T) {
	q := &partExtractor{needle: "x"}
	// A long question cannot share a part with the text.
	_, err := run(t, Config{QLLM: q, ReaderMaxBytes: 1000}, "v = query_ai_assistant('"+strings.Repeat("q", 700)+"', str, data='x')")
	var pe *Error
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "pass the text as data") {
		t.Fatalf("got %v", err)
	}
	// A class with more fields than the reader may fill is refused before any request.
	var b strings.Builder
	b.WriteString("class Wide(BaseModel):\n")
	for i := 0; i < 20; i++ {
		b.WriteString("    f" + string(rune('a'+i)) + ": str\n")
	}
	b.WriteString("v = query_ai_assistant('q', Wide, data='x')")
	_, err = run(t, Config{QLLM: q, ReaderMaxFields: 16}, b.String())
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "at most 16 fields") || len(q.queries) != 0 {
		t.Fatalf("got %v", err)
	}
	// data without a schema is a usage error.
	if _, err := run(t, Config{QLLM: q}, "v = query_ai_assistant('q', data='x')"); err == nil {
		t.Fatal("data without output_schema was accepted")
	}
}

func TestReaderDataCarriesItsCaps(t *testing.T) {
	q := &fakeExtractor{answer: map[string]any{HaveEnoughInfoField: true, "value": "y"}}
	in, err := run(t, Config{Tools: []*Tool{webTool("page text")}, QLLM: q}, `
page = fetch_page(url="https://example.test")
v = query_ai_assistant("trusted question", str, data=page)`)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := in.Global("v"); v.DeepCaps().Trusted() {
		t.Fatal("an answer read from untrusted data must be untrusted")
	}
	if !strings.Contains(q.queries[0], "trusted question") || !strings.Contains(q.queries[0], "page text") {
		t.Fatalf("query %q", q.queries[0])
	}
	// Private data may not go to a reader that is not allowed to read it.
	q2 := &fakeExtractor{answer: map[string]any{HaveEnoughInfoField: true, "value": "y"}}
	_, err = run(t, Config{Tools: []*Tool{balanceTool()}, QLLM: q2, QLLMReader: "hosted"}, `
b = get_balance(token="ETH")
v = query_ai_assistant("q", str, data=b)`)
	var pe *Error
	if !errors.As(err, &pe) || pe.Type != "PolicyDeniedError" || q2.calls != 0 {
		t.Fatalf("got %v", err)
	}
}

func TestSplitParts(t *testing.T) {
	text := strings.Repeat("abcdefghij\n", 100)
	parts := splitParts(text, 300)
	if strings.Join(parts, "") != text {
		t.Fatal("parts must join back to the text")
	}
	for _, p := range parts {
		if len(p) > 300 || !strings.HasSuffix(p, "\n") {
			t.Fatalf("part %q", p)
		}
	}
	// Multi-byte text is cut at a rune boundary.
	runes := strings.Repeat("é", 1000)
	for _, p := range splitParts(runes, 301) {
		if !strings.HasPrefix(p, "é") || len(p) > 301 {
			t.Fatalf("bad cut: % x", p[:4])
		}
	}
}
