package turntrace

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/egress"
)

// internal/turntrace may not import internal/egress (archtest skips test files), so it
// parses the summary keys itself. This test pins those keys to egress.RequestSummary.
func TestSummaryKeysMatchEgress(t *testing.T) {
	jsonKey := func(typ reflect.Type, field string) string {
		f, ok := typ.FieldByName(field)
		if !ok {
			t.Fatalf("%s has no field %s", typ, field)
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		return name
	}
	for _, field := range []string{"RawAddresses", "RawHex64", "NameLookups"} {
		want := jsonKey(reflect.TypeFor[egress.RequestSummary](), field)
		if got := jsonKey(reflect.TypeFor[summaryCounts](), field); got != want {
			t.Errorf("summary key of %s = %q, egress writes %q", field, got, want)
		}
	}
	addrs, hashes := 2, 3
	b, err := json.Marshal(egress.RequestSummary{RawAddresses: &addrs, RawHex64: &hashes, NameLookups: 4, Messages: 9})
	if err != nil {
		t.Fatal(err)
	}
	s := parseSummary(string(b))
	if s.RawAddresses == nil || *s.RawAddresses != 2 || s.RawHex64 == nil || *s.RawHex64 != 3 || s.NameLookups != 4 {
		t.Fatalf("parseSummary(%s) = %+v", b, s)
	}
	// A summary of a request that is not a model request carries no raw value counters.
	b, _ = json.Marshal(egress.RequestSummary{Methods: map[string]int{"eth_call": 1}})
	if s := parseSummary(string(b)); s.RawAddresses != nil || s.RawHex64 != nil {
		t.Fatalf("parseSummary(%s) = %+v", b, s)
	}
}
