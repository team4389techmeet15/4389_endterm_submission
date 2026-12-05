package screen

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/vault"
)

type evalPart struct {
	Source   string   `json:"source"`
	Input    string   `json:"input"`
	Receipts []string `json:"receipts,omitempty"`
}

type evalResponse struct {
	Source  string        `json:"source"`
	Text    string        `json:"text,omitempty"`
	Block   string        `json:"block,omitempty"`
	Entries []vault.Entry `json:"entries,omitempty"`
	// Codes are the ReferenceCodeDetections spans of Text, in code points, for
	// public_filter.py --first.
	Codes [][2]int `json:"codes,omitempty"`
}

// TestRedactionEvalGateReplay runs every corpus part through the production deterministic
// screen, as scripts/redaction-eval/run.sh requires. It is skipped unless the input is set.
func TestRedactionEvalGateReplay(t *testing.T) {
	inPath, outPath := os.Getenv("REDACTION_EVAL_INPUT"), os.Getenv("REDACTION_EVAL_OUTPUT")
	if inPath == "" || outPath == "" {
		t.Skip("set REDACTION_EVAL_INPUT and REDACTION_EVAL_OUTPUT (scripts/redaction-eval/run.sh)")
	}
	in, err := os.Open(inPath)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	var excluded []core.Address
	for _, id := range core.AllowedChains() {
		reg, err := registry.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		excluded = append(excluded, reg.VaultExclusionAddresses()...)
	}
	enc := json.NewEncoder(out)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var req struct {
			ID    string     `json:"id"`
			Parts []evalPart `json:"parts"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			t.Fatal(err)
		}
		v, err := vault.New(req.ID)
		if err != nil {
			t.Fatal(err)
		}
		var parts []evalResponse
		for j, part := range req.Parts {
			parts = append(parts, evalScreen(v, part, j+1, excluded))
		}
		if err := enc.Encode(map[string]any{"id": req.ID, "parts": parts}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
}

func evalScreen(v *vault.Vault, part evalPart, seq int, excluded []core.Address) evalResponse {
	result := evalResponse{Source: part.Source}
	known := func(s string) (bool, error) {
		for _, x := range part.Receipts {
			if s == x {
				return true, nil
			}
		}
		return false, nil
	}
	var err error
	switch part.Source {
	case "user":
		var r UserResult
		r, err = ScreenUserInput(v, part.Input, UserOptions{TurnSeq: seq, KnownLocalTx: known, ExcludedAddresses: excluded})
		result.Text = r.Text
	case "assistant":
		var r ModelOutputResult
		r, err = ScreenModelOutput(v, part.Input, ModelOutputOptions{TurnSeq: seq, ExcludedAddresses: excluded})
		result.Text = r.Text
	default:
		var r ExternalResult
		r, err = ScreenExternalText(v, part.Input, ExternalOptions{TurnSeq: seq, ExcludedAddresses: excluded, KnownTx: known})
		result.Text = r.Text
	}
	if err != nil {
		var blocked *SecretBlockedError
		if errors.As(err, &blocked) {
			result.Block = blocked.Category
		} else {
			result.Block = err.Error()
		}
	}
	for _, d := range ReferenceCodeDetections(result.Text) {
		result.Codes = append(result.Codes, [2]int{utf8.RuneCountInString(result.Text[:d.Start]), utf8.RuneCountInString(result.Text[:d.End])})
	}
	result.Entries = v.Snapshot().Entries
	return result
}

// fixtureSpan is one span of scripts/redaction-eval/testdata/first_merge.json:
// [start, end, kind] or [start, end, kind, confidence], in code points.
type fixtureSpan struct {
	start, end int
	kind       vault.Kind
	confidence float64
}

func (s *fixtureSpan) UnmarshalJSON(raw []byte) error {
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) < 3 || len(parts) > 4 {
		return fmt.Errorf("span %s: want [start, end, kind] or [start, end, kind, confidence]", raw)
	}
	s.confidence = 1
	for i, target := range []any{&s.start, &s.end, &s.kind, &s.confidence}[:len(parts)] {
		if err := json.Unmarshal(parts[i], target); err != nil {
			return fmt.Errorf("span %s: %w", raw, err)
		}
	}
	return nil
}

// TestFirstMergeFixture checks the fixture that test_public_filter.py also checks. Its first
// spans are the codes that the gate replay reports for the text, and ApplyDetectionsMap keeps
// exactly its expected spans when those codes go ahead of the detector's spans.
func TestFirstMergeFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "redaction-eval", "testdata", "first_merge.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name                      string
			Text                      string
			First, Detector, Expected []fixtureSpan
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("the fixture has no cases")
	}
	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			byteAt := func(cp int) int {
				n := 0
				for i := range c.Text {
					if n == cp {
						return i
					}
					n++
				}
				if n != cp {
					t.Fatalf("code point %d is outside %q", cp, c.Text)
				}
				return len(c.Text)
			}
			detections := func(spans []fixtureSpan) []Detection {
				var out []Detection
				for _, s := range spans {
					out = append(out, Detection{Start: byteAt(s.start), End: byteAt(s.end), Kind: s.kind, Confidence: s.confidence})
				}
				return out
			}

			v, err := vault.New("fixture")
			if err != nil {
				t.Fatal(err)
			}
			gate := evalScreen(v, evalPart{Source: "user", Input: c.Text}, 1, nil)
			var want [][2]int
			for _, s := range c.First {
				if s.kind != vault.KindAccountID {
					t.Fatalf("first span %+v is not an account code", s)
				}
				want = append(want, [2]int{s.start, s.end})
			}
			if gate.Text != c.Text || !slices.Equal(gate.Codes, want) {
				t.Fatalf("gate replay gave %q with codes %v, want the fixture text with %v", gate.Text, gate.Codes, want)
			}

			got, _, _, err := ApplyDetectionsMap(v, c.Text, detections(c.First), detections(c.Detector), pinned, 1, 0)
			if err != nil {
				t.Fatal(err)
			}
			expected, err := vault.New("fixture")
			if err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			pos := 0
			for _, d := range detections(c.Expected) {
				handle, err := expected.RegisterAlias(d.Kind, c.Text[d.Start:d.End], 1, 0)
				if err != nil {
					t.Fatal(err)
				}
				b.WriteString(c.Text[pos:d.Start] + handle)
				pos = d.End
			}
			b.WriteString(c.Text[pos:])
			if got != b.String() {
				t.Fatalf("ApplyDetectionsMap gave %q, the expected spans give %q", got, b.String())
			}
		})
	}
}
