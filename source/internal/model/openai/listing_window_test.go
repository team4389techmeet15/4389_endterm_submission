package openai

import (
	"maps"
	"testing"
)

// A listing's window is the smallest one it states for a model: OpenRouter lists the model's
// own window and the routed provider's, which can be smaller.
func TestParseContextWindowsTakesTheSmallestStated(t *testing.T) {
	body := []byte(`{"data":[
		{"id":"router/model","context_length":200000,"top_provider":{"context_length":32768}},
		{"id":"together/model","context_length":131072},
		{"id":"groq/model","context_window":8192},
		{"id":"provider-only","top_provider":{"context_length":65536}},
		{"id":"none"},
		{"context_length":4096}
	]}`)
	want := map[string]int{"router/model": 32768, "together/model": 131072, "groq/model": 8192, "provider-only": 65536}
	if got := parseContextWindows(body); !maps.Equal(got, want) {
		t.Fatalf("windows = %v, want %v", got, want)
	}
	if got := parseContextWindows([]byte(`{"data":[{"id":"m"}]}`)); got != nil {
		t.Fatalf("a listing with no window = %v, want nil", got)
	}
	if got := parseContextWindows([]byte(`not json`)); got != nil {
		t.Fatalf("a bad listing = %v, want nil", got)
	}
}
