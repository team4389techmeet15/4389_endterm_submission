package openai

import (
	"encoding/json"
	"strings"
	"testing"
)

// scanAll feeds chunks and returns everything the scanner emitted.
func scanAll(chunks []string) string {
	var s replyScanner
	var out strings.Builder
	for _, c := range chunks {
		out.WriteString(s.feed(c))
	}
	return out.String()
}

func TestReplyScannerMatchesEncodingJSONAtEverySplit(t *testing.T) {
	cases := []struct {
		raw     string
		streams bool
	}{
		{`{"tool":"reply","args":{"text":"plain"}}`, true},
		{"{ \"tool\" : \"reply\" ,\n \"args\" : { \"text\" : \"a\\\"b\\\\c\\/d\\b\\f\\n\\r\\t\" } }", true},
		{`{"tool":"reply","args":{"text":"caf\u00e9 \ud83d\ude80 \u20AC"}}`, true},
		{`{"tool":"reply","args":{"text":"lone high \ud83d then text"}}`, true},
		{`{"tool":"reply","args":{"text":"lone high then escape \ud83d\n"}}`, true},
		{`{"tool":"reply","args":{"text":"high high low \ud83d\ud83d\ude80"}}`, true},
		{`{"tool":"reply","args":{"text":"lone low \ude80 x"}}`, true},
		{`{"tool":"reply","args":{"text":"high at end \ud83d"}}`, true},
		{`{"tool":"reply","args":{"text":"raw 🚀 é"}}`, true},
		{`{"t\u006fol":"reply","args":{"t\u0065xt":"escaped keys"}}`, true},
		{`{"tool":"reply","x":[1,{"text":"no"},true,null,-2.5e3],"args":{"text":"after other values"}}`, true},
		{`{"tool":"reply","args":{"text":"first","more":{"text":"nested"}}}`, true},
		{`{"args":{"text":"args before tool"},"tool":"reply"}`, false},
		{`{"tool":"web_search","args":{"text":"not a reply"}}`, false},
		{`{"tool":"replyx","args":{"text":"no"}}`, false},
		{`{"tool":"reply","args":{"text":5}}`, false},
	}
	for _, tc := range cases {
		want := ""
		if tc.streams {
			var obj struct {
				Args struct {
					Text string `json:"text"`
				} `json:"args"`
			}
			if err := json.Unmarshal([]byte(tc.raw), &obj); err != nil {
				t.Fatalf("case %s is not JSON: %v", tc.raw, err)
			}
			want = obj.Args.Text
		}
		if got := scanAll([]string{tc.raw}); got != want {
			t.Fatalf("whole %s: got %q, want %q", tc.raw, got, want)
		}
		for i := 1; i < len(tc.raw); i++ {
			if got := scanAll([]string{tc.raw[:i], tc.raw[i:]}); got != want {
				t.Fatalf("split at %d of %s: got %q, want %q", i, tc.raw, got, want)
			}
		}
		bytewise := make([]string, len(tc.raw))
		for i := 0; i < len(tc.raw); i++ {
			bytewise[i] = tc.raw[i : i+1]
		}
		if got := scanAll(bytewise); got != want {
			t.Fatalf("bytewise %s: got %q, want %q", tc.raw, got, want)
		}
	}
}

func TestReplyScannerStopsAtTheEndOfTheObject(t *testing.T) {
	if got := scanAll([]string{`{"tool":"reply","args":{"text":"one"}}{"tool":"reply","args":{"text":"two"}}`}); got != "one" {
		t.Fatalf("got %q", got)
	}
	if got := scanAll([]string{`not json {"tool":"reply","args":{"text":"x"}}`}); got != "" {
		t.Fatalf("prose before the object emitted %q", got)
	}
	deep := `{"tool":"reply","x":` + strings.Repeat("[", maxScanDepth+5) + `,"args":{"text":"x"}}`
	if got := scanAll([]string{deep}); got != "" {
		t.Fatalf("deep nesting emitted %q", got)
	}
	if got := scanAll([]string{`{"tool":"reply","args":{"text":"a` + "\x01" + `b"}}`}); got != "a" {
		t.Fatalf("raw control byte: got %q, want output to stop", got)
	}
}
