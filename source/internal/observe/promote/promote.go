// Package promote writes the scenario seed of a stored turn
// (docs/design/observability-replay.md, Section 7.9).
//
// The seed has its own versioned format, observe.scenario_seed version 1, in a small subset
// of YAML: block maps and lists, double-quoted strings, integers and booleans. It holds
// structural data only: the configuration that shaped the turn, the trajectory of its steps,
// an expectation template, and one TODO placeholder for each user message and each tool
// result. It copies no user text, no argument value and no result data, so it needs no
// scrubbing step that can miss a value. Every string in it comes from the structural trace,
// whose strings already passed the token rule, a closed list or the catalog rule.
package promote

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/turntrace"
)

// Kind and Version name the seed format.
const (
	Kind    = "observe.scenario_seed"
	Version = 1
	// TODO marks a value that the author of a scenario writes.
	TODO = "TODO"
)

const header = `# Scenario seed of one recorded turn. It holds structural data only: no user text,
# argument value or result data. Write synthetic text and synthetic results in place of
# each TODO.
`

// Seed reads one turn and returns its seed.
func Seed(ctx context.Context, r *ostore.Reader, turnID string) ([]byte, error) {
	rows, err := turntrace.Load(ctx, r, turnID)
	if err != nil {
		return nil, err
	}
	refs, err := r.ListTurnRefs(ctx, rows.Turn.ConversationID)
	if err != nil {
		return nil, err
	}
	var seqs []int
	for _, ref := range refs {
		if ref.TurnSeq <= rows.Turn.TurnSeq {
			seqs = append(seqs, ref.TurnSeq)
		}
	}
	slices.Sort(seqs)
	return Render(turntrace.Build(rows, turntrace.Options{}), seqs), nil
}

// Render returns the seed of a structural trace. userTurns are the turn numbers of the
// conversation's user messages up to and including the turn.
func Render(t turntrace.TurnTrace, userTurns []int) []byte {
	tu := t.Turn
	steps := list{}
	results := list{}
	for _, s := range t.Steps {
		step := mapping{{"n", s.N}, {"kind", s.Kind}}
		switch {
		case s.ModelStep != nil:
			calls := list{}
			for _, c := range s.ModelStep.Calls {
				calls = append(calls, mapping{{"tool", c.Tool}, {"args_shape", shape(c.ArgsShape)}})
			}
			step = append(step, pair{"tool", ""}, pair{"outcome", s.Outcome}, pair{"code", s.Code}, pair{"gate", ""}, pair{"rule", ""}, pair{"calls", calls})
		case s.ToolStep != nil:
			ts := s.ToolStep
			gate, rule := "", ""
			if ts.Policy != nil {
				gate, rule = ts.Policy.Gate, ts.Policy.Rule
			}
			step = append(step, pair{"tool", ts.Tool}, pair{"args_shape", shape(ts.ArgsShape)}, pair{"outcome", s.Outcome}, pair{"code", s.Code},
				pair{"gate", gate}, pair{"rule", rule})
			if ts.Result != nil && (ts.Policy == nil || ts.Policy.Ran) {
				results = append(results, mapping{{"step", s.N}, {"tool", ts.Tool}, {"status", ts.Result.Status}, {"result", TODO}})
			}
		default:
			step = append(step, pair{"outcome", s.Outcome}, pair{"code", s.Code})
		}
		steps = append(steps, step)
	}
	codes := list{}
	seen := map[string]bool{}
	for _, sig := range t.Diagnosis.Signals {
		if !seen[sig.Code] {
			seen[sig.Code] = true
			codes = append(codes, sig.Code)
		}
	}
	users := list{}
	for _, n := range userTurns {
		users = append(users, mapping{{"turn_seq", n}, {"text", TODO}})
	}
	doc := mapping{
		{"kind", Kind},
		{"version", Version},
		{"source", mapping{
			{"turn_id", tu.ID}, {"config_hash", shortHash(t.Config.ConfigHash)}, {"model_id", t.Config.ModelID}, {"profile", tu.ProfileName},
			{"wire", t.Config.Wire}, {"privacy_mode", tu.PrivacyMode}, {"build_revision", tu.BuildRevision},
		}},
		{"trajectory", steps},
		{"expect", mapping{{"final_state", tu.State}, {"outcome_code", tu.OutcomeCode}, {"codes", codes}, {"diagnosis_class", t.Diagnosis.Class}}},
		{"inputs", mapping{{"user_messages", users}, {"tool_results", results}}},
	}
	var b strings.Builder
	b.WriteString(header)
	write(&b, doc, 0)
	return []byte(b.String())
}

// shortHash is the first 12 digits of a config hash, the form the text output prints and
// diff takes. The tripwire reads a whole hash, 64 hex digits, as a possible key.
func shortHash(h string) string {
	if len(h) == 64 {
		return h[:12]
	}
	return h
}

func shape(s turntrace.ArgsShape) mapping {
	keys := mapping{}
	for _, k := range slices.Sorted(maps.Keys(s.Keys)) {
		keys = append(keys, pair{k, s.Keys[k]})
	}
	return mapping{{"not_an_object", s.NotAnObject}, {"keys", keys}, {"unknown_keys", s.UnknownKeys}}
}

// The document tree: a mapping keeps its keys in order. A scalar is a string, an int or a
// bool.
type (
	pair struct {
		key   string
		value any
	}
	mapping []pair
	list    []any
)

// write emits v at the indent, as a block map or a block list.
func write(b *strings.Builder, v any, indent int) {
	pad := strings.Repeat(" ", indent)
	switch v := v.(type) {
	case mapping:
		for _, p := range v {
			b.WriteString(pad + key(p.key) + ":")
			writeValue(b, p.value, indent)
		}
	case list:
		for _, item := range v {
			switch item := item.(type) {
			case mapping:
				if len(item) == 0 {
					b.WriteString(pad + "- {}\n")
					continue
				}
				var sub strings.Builder
				write(&sub, item, indent+2)
				b.WriteString(pad + "- " + strings.TrimPrefix(sub.String(), pad+"  "))
			default:
				b.WriteString(pad + "- " + scalar(item) + "\n")
			}
		}
	}
}

func writeValue(b *strings.Builder, v any, indent int) {
	switch v := v.(type) {
	case mapping:
		if len(v) == 0 {
			b.WriteString(" {}\n")
			return
		}
		b.WriteString("\n")
		write(b, v, indent+2)
	case list:
		if len(v) == 0 {
			b.WriteString(" []\n")
			return
		}
		b.WriteString("\n")
		write(b, v, indent+2)
	default:
		b.WriteString(" " + scalar(v) + "\n")
	}
}

func scalar(v any) string {
	switch v := v.(type) {
	case string:
		return quote(v)
	case int:
		return strconv.Itoa(v)
	case bool:
		return strconv.FormatBool(v)
	}
	panic(fmt.Sprintf("promote: no YAML form for %T", v))
}

var plainKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func key(k string) string {
	if plainKey.MatchString(k) {
		return k
	}
	return quote(k)
}

// quote writes s as a YAML double-quoted string with every byte outside printable ASCII
// escaped.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r >= 0x20 && r < 0x7f:
			b.WriteRune(r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			fmt.Fprintf(&b, `\U%08X`, r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
