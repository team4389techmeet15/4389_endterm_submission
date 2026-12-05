package promote

import (
	"strings"
	"testing"
)

func TestYAMLScalarsAndContainers(t *testing.T) {
	var b strings.Builder
	write(&b, mapping{
		{"plain", "a \"quoted\" back\\slash\tand \u00e9 and \U0001F600"},
		{"odd key", 1},
		{"flag", true},
		{"empty_map", mapping{}},
		{"empty_list", list{}},
		{"items", list{"x", mapping{{"a", 1}, {"b", list{2}}}, mapping{}}},
	}, 0)
	want := `plain: "a \"quoted\" back\\slash\u0009and \u00E9 and \U0001F600"
"odd key": 1
flag: true
empty_map: {}
empty_list: []
items:
  - "x"
  - a: 1
    b:
      - 2
  - {}
`
	if got := b.String(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
