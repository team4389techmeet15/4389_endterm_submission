package html

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/turn"
	"accesslayer/internal/turntrace"
)

func TestCheckFindsSecretsInsideOneValue(t *testing.T) {
	key := sha256.Sum256([]byte("html planted private key"))
	cell := func(v string) string { return "<tr><td>profile</td><td>" + v + "</td></tr>" }
	hits := map[string]string{
		"api key":     "sk-planted-" + hex.EncodeToString(key[:12]),
		"private key": "private key 0x" + hex.EncodeToString(key[:]),
		"address":     "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
		"seed phrase": "test test test test test test test test test test test junk",
	}
	for name, v := range hits {
		var trip *TripwireError
		if err := Check([]byte("<table>" + cell(v) + "</table>")); !errors.As(err, &trip) || strings.Contains(err.Error(), v) {
			t.Errorf("%s: Check = %v", name, err)
		}
	}
	// Words of cells side by side are not one phrase.
	var row strings.Builder
	for range 20 {
		row.WriteString("<tr><td>step</td><td>(unknown)</td><td>unknown_tool</td><td>model</td></tr>")
	}
	if err := Check([]byte("<table>" + row.String() + "</table>")); err != nil {
		t.Fatalf("a column of list words: %v", err)
	}
}

// Every fixed sentence of the policy explanation passes the tripwire on its own.
func TestPolicySentencesPassTheTripwire(t *testing.T) {
	codes := []string{turn.CodeBudgetEnded, turn.CodeTooManyCalls, turn.CodeUnknownTool, turn.CodeEffectWithInteractive, turn.CodeOneEffect,
		turn.CodeOneInteractive, turn.CodeToolPaused, turn.CodeRepeatedCall, turn.CodeInvalidArguments, turn.CodePageTextInTurn,
		turn.CodeDraftsOffInTurn, turn.CodeSearchNotFirst, turn.CodeDraftInTurn, turn.CodeExplainOnly,
		turn.CodeTrifectaEgress, turn.CodeUntrustedWrite, turn.CodeUntrustedPermission, turn.CodeRecipientNotInRequest, "other"}
	all := turn.FlagsTrace{PageText: true, WebCall: true, PrivateRead: true, Drafted: true, DraftsOff: true, ConvPrivate: true, ConvUntrusted: true}
	spec := &turn.SpecTrace{Reads: "private", Ingests: true, Egress: "free_text", Effect: "local_write", Spends: "x402_budget", Interactive: true}
	for _, gate := range []string{turn.GateGuard, turn.GateSchema, turn.GatePolicy, turn.GateTool, "other"} {
		for _, code := range codes {
			p := turn.PolicyTrace{V: 1, Known: true, Spec: spec, Gate: gate, Rule: code, FlagsAfter: all,
				Counters: turn.Counters{RepeatCount: 2, FailStreak: 3}, Policy: &turn.PolicyInput{FlagsBefore: all, Answer: "deny", Code: code}}
			var page strings.Builder
			for _, l := range turntrace.PolicyLines(p) {
				page.WriteString("<p>" + l + "</p>")
			}
			if err := Check([]byte(page.String())); err != nil {
				t.Errorf("gate %s rule %s: %v\n%s", gate, code, err, page.String())
			}
		}
	}
}

func TestRenderWritesStructuralDataOnly(t *testing.T) {
	tr := turntrace.TurnTrace{SchemaVersion: 1, Kind: turntrace.Kind, Content: turntrace.ContentStructural,
		Turn: turntrace.Turn{ID: "turn_x", ConversationID: "conv_x", State: "answered"}, Diagnosis: turntrace.Diagnosis{Class: turntrace.ClassNone}}
	page, err := Render(tr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), `content="default-src 'none'; style-src 'unsafe-inline'"`) {
		t.Fatal("no CSP meta tag")
	}
	tr.Content, tr.ModelView = turntrace.ContentModelView, &turntrace.ModelView{UserText: "text"}
	if _, err := Render(tr); !errors.Is(err, ErrModelView) {
		t.Fatalf("Render of a model view = %v", err)
	}
}

// No value passes as trusted markup: the source converts nothing to a template type.
func TestNoTrustedMarkup(t *testing.T) {
	src, err := os.ReadFile("html.go")
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`template\.(HTML|HTMLAttr|CSS|JS|JSStr|URL|Srcset)\b`).Find(src); m != nil {
		t.Fatalf("html.go uses %s", m)
	}
}
