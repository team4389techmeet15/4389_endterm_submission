package turntrace

import (
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/turn"
)

var draftSpecTrace = &turn.SpecTrace{Reads: "private", Egress: "none", Effect: "draft", Spends: "none"}

func TestPolicyLinesByCode(t *testing.T) {
	const draftLine = "This tool reads your private data and saves a draft for your review."
	guard := func(code string) turn.PolicyTrace {
		return turn.PolicyTrace{V: 1, Known: true, Spec: draftSpecTrace, Gate: turn.GateGuard, Rule: code,
			Counters: turn.Counters{FailStreak: 3, RepeatCount: 2}}
	}
	policy := func(code string) turn.PolicyTrace {
		before := turn.FlagsTrace{PageText: true, WebCall: true}
		return turn.PolicyTrace{V: 1, Known: true, Spec: draftSpecTrace, Gate: turn.GatePolicy, Rule: code, FlagsAfter: before,
			Policy: &turn.PolicyInput{FlagsBefore: before, TurnKind: "user", Answer: "deny", Code: code}}
	}
	const flagsBefore = "Before this call, outside text was in the turn and a web tool had run."
	for _, tc := range []struct {
		name  string
		trace turn.PolicyTrace
		want  []string
	}{
		{"budget_ended", guard(turn.CodeBudgetEnded), []string{draftLine, "The call did not run because the turn had used up its steps, tool calls or time."}},
		{"too_many_calls", guard(turn.CodeTooManyCalls), []string{draftLine, "The call did not run because the model asked for more calls in one step than the limit allows."}},
		{"unknown_tool", turn.PolicyTrace{V: 1, Gate: turn.GateGuard, Rule: turn.CodeUnknownTool},
			[]string{"The model called a tool that is not in the tool list.", "The call did not run because no tool has that name."}},
		{"effect_with_ask_user", guard(turn.CodeEffectWithInteractive), []string{draftLine, "The call did not run because an action with an effect cannot share a step with a question for you."}},
		{"one_effect_in_a_step", guard(turn.CodeOneEffect), []string{draftLine, "The call did not run because only one action with an effect runs in each step."}},
		{"one_interactive_in_a_step", guard(turn.CodeOneInteractive), []string{draftLine, "The call did not run because only one question for you runs in each step."}},
		{"tool_paused", guard(turn.CodeToolPaused), []string{draftLine, "The call did not run because this tool failed or was refused 3 times in a row, so it is paused for the rest of the turn."}},
		{"repeated_call", guard(turn.CodeRepeatedCall), []string{draftLine, "The call did not run because the same call had already run 2 times with the same result."}},
		{"invalid_arguments", turn.PolicyTrace{V: 1, Known: true, Spec: draftSpecTrace, Gate: turn.GateSchema, Rule: turn.CodeInvalidArguments},
			[]string{draftLine, "The call did not run because its arguments did not match the tool's schema."}},
		{"page_text_in_turn", policy(turn.CodePageTextInTurn), []string{draftLine, flagsBefore,
			"The policy refused the call because outside text was already in this turn, and no draft, permission or saved change is made after that."}},
		{"drafts_off_in_turn", policy(turn.CodeDraftsOffInTurn), []string{draftLine, flagsBefore,
			"The policy refused the call because an earlier draft in this turn was refused for safety, which turns drafts off for the turn."}},
		{"search_not_first", policy(turn.CodeSearchNotFirst), []string{draftLine, flagsBefore,
			"The policy refused the call because a web search runs only before any web tool or private read in a turn."}},
		{"draft_in_turn", policy(turn.CodeDraftInTurn), []string{draftLine, flagsBefore,
			"The policy refused the call because this turn saved a draft, and a turn with a draft reads no outside text."}},
		{"explain_only", policy(turn.CodeExplainOnly), []string{draftLine, flagsBefore,
			"The policy refused the call because Explain only mode is on for this conversation, and tools with effects do not run in it."}},
		{"trifecta_egress", turn.PolicyTrace{V: 1, Known: true, Spec: &turn.SpecTrace{Reads: "nothing", Ingests: true, Egress: "free_text", Effect: "none", Spends: "x402_budget"},
			Gate: turn.GatePolicy, Rule: turn.CodeTrifectaEgress, FlagsAfter: turn.FlagsTrace{ConvPrivate: true, ConvUntrusted: true},
			Policy: &turn.PolicyInput{FlagsBefore: turn.FlagsTrace{ConvPrivate: true, ConvUntrusted: true}, TurnKind: "user", Answer: "deny", Code: turn.CodeTrifectaEgress}},
			[]string{"This tool can return outside text (a web page or document), sends text that the model wrote off this computer and pays from the x402 budget.",
				"Before this call, private data was read in an earlier turn and outside text entered an earlier turn.",
				"The policy refused the call because this conversation already read both private data and outside text, so web searches and untrusted links are blocked."}},
		{"untrusted_write", policy(turn.CodeUntrustedWrite), []string{draftLine, flagsBefore,
			"The policy refused the call because outside text entered this conversation, so saved local changes are blocked in it."}},
		{"untrusted_permission", policy(turn.CodeUntrustedPermission), []string{draftLine, flagsBefore,
			"The policy refused the call because a permission request cannot use a value from an untrusted source."}},
		{"recipient_not_in_request", policy(turn.CodeRecipientNotInRequest), []string{draftLine, flagsBefore,
			"The policy refused the call because the draft used a recipient from an earlier message while another contact or address appeared in this message."}},
		{"the tool ran and set flags", turn.PolicyTrace{V: 1, Known: true, Spec: &turn.SpecTrace{Reads: "nothing", Ingests: true, Egress: "url", Effect: "none", Spends: "none"},
			Gate: turn.GateTool, Ran: true, Policy: &turn.PolicyInput{TurnKind: "user", Answer: "allow"}, FlagsAfter: turn.FlagsTrace{PageText: true, WebCall: true}},
			[]string{"This tool can return outside text (a web page or document) and requests a web page.", "Before this call, none of the turn's flags was set.",
				"Every check passed and the tool ran.", "With this call, outside text entered the turn and a web tool ran."}},
		{"the tool ran and set nothing new", turn.PolicyTrace{V: 1, Known: true, Spec: &turn.SpecTrace{Reads: "nothing", Egress: "none", Effect: "none", Spends: "none"},
			Gate: turn.GateTool, Ran: true, Policy: &turn.PolicyInput{FlagsBefore: turn.FlagsTrace{Drafted: true}}, FlagsAfter: turn.FlagsTrace{Drafted: true}},
			[]string{"This tool reads no private data, sends nothing off this computer and changes nothing.", "Before this call, a draft was saved.", "Every check passed and the tool ran."}},
		{"an unknown code", guard("other"), []string{draftLine, "The call stopped at a check that this view does not describe."}},
		{"a refusal of the policy with its code only in the policy part", turn.PolicyTrace{V: 1, Known: true, Spec: draftSpecTrace, Gate: turn.GatePolicy,
			Policy: &turn.PolicyInput{Code: turn.CodeExplainOnly}},
			[]string{draftLine, "Before this call, none of the turn's flags was set.",
				"The policy refused the call because Explain only mode is on for this conversation, and tools with effects do not run in it."}},
		{"a follow-up turn that diagnoses a revert", turn.PolicyTrace{V: 1, Known: true, Spec: draftSpecTrace, Gate: turn.GatePolicy, Rule: turn.CodeEventTurn,
			FlagsAfter: turn.FlagsTrace{PrivateRead: true, Diagnose: true},
			Policy:     &turn.PolicyInput{FlagsBefore: turn.FlagsTrace{PrivateRead: true, Diagnose: true}, TurnKind: "event", Answer: "deny", Code: turn.CodeEventTurn}},
			[]string{draftLine, "Before this call, a tool had read your private data and the turn was a follow-up to a reverted payment, in which only tools that read can run.",
				"The policy refused the call because a settlement follow-up turn does not allow this tool."}},
		{"a read that ran in a follow-up turn", turn.PolicyTrace{V: 1, Known: true, Spec: &turn.SpecTrace{Reads: "private", Egress: "resolved", Effect: "none", Spends: "none"},
			Gate: turn.GateTool, Ran: true, FlagsAfter: turn.FlagsTrace{PrivateRead: true, Diagnose: true},
			Policy: &turn.PolicyInput{FlagsBefore: turn.FlagsTrace{Diagnose: true}, TurnKind: "event", Answer: "allow"}},
			[]string{"This tool reads your private data and sends values that the app resolved to a service you set up.",
				"Before this call, the turn was a follow-up to a reverted payment, in which only tools that read can run.",
				"Every check passed and the tool ran.", "With this call, a tool read your private data."}},
	} {
		if got := PolicyLines(tc.trace); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: PolicyLines =\n%q\nwant\n%q", tc.name, got, tc.want)
		}
	}
}

// Every guard, schema and Decide code that internal/turn declares has its own sentence, so a
// new code without one fails here. The test reads the constants from the package source.
func TestPolicyLinesNameEveryCodeOfTurn(t *testing.T) {
	// Lowercase Code constants of internal/turn that never decide a gate: internal is the
	// result of a tool that ran, and result_not_recorded is written by replay.
	notRules := map[string]bool{turn.CodeInternal: true, turn.CodeResultNotRecorded: true}
	files, err := filepath.Glob(filepath.Join("..", "turn", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	fset := gotoken.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != gotoken.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if !strings.HasPrefix(name.Name, "Code") || !name.IsExported() || i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != gotoken.STRING {
						continue
					}
					v, err := strconv.Unquote(lit.Value)
					if err != nil || v != strings.ToLower(v) || notRules[v] {
						continue
					}
					codes = append(codes, v)
				}
			}
		}
	}
	if len(codes) < 15 {
		t.Fatalf("found %d codes in internal/turn, want at least 15: %v", len(codes), codes)
	}
	for _, code := range codes {
		for _, gate := range []string{turn.GateGuard, turn.GateSchema, turn.GatePolicy} {
			lines := PolicyLines(turn.PolicyTrace{V: 1, Gate: gate, Rule: code})
			if lines[len(lines)-1] == lineUnknownReason {
				t.Errorf("code %s at gate %s has no sentence of its own", code, gate)
			}
		}
	}
}

// A trace whose strings fall outside their lists, such as one written by another build or
// changed by hand, gives only fixed text.
func TestPolicyLinesNeverEchoTheTrace(t *testing.T) {
	p := newPlantedValues()
	planted := []string{p.privateKey, p.address, p.email, p.seed, p.apiKey, p.person, "zzz", "0xabc"}
	tr := turn.PolicyTrace{V: 1, Known: true, Gate: "zzz", Rule: p.privateKey,
		Spec:   &turn.SpecTrace{Reads: p.address, Egress: "zzz", Effect: p.seed, Spends: p.person},
		Policy: &turn.PolicyInput{Fields: []turn.FieldTrace{{Name: p.email, Role: p.apiKey, Kind: "zzz", Origin: p.person, Authority: p.seed}}, TurnKind: p.email, Answer: p.seed, Code: p.address}}
	got := PolicyLines(tr)
	want := []string{"This tool has an ability that this view does not name.", "Before this call, none of the turn's flags was set.", lineUnknownReason}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PolicyLines = %q, want %q", got, want)
	}
	tr.Gate, tr.Rule = turn.GateGuard, "0xabc"+strings.Repeat("d", 60)
	got = append(got, PolicyLines(tr)...)
	tr.Gate, tr.Rule, tr.Policy.Code = turn.GatePolicy, "", p.email
	got = append(got, PolicyLines(tr)...)
	joined := strings.ToLower(strings.Join(got, "\n"))
	for _, s := range planted {
		if strings.Contains(joined, strings.ToLower(s)) {
			t.Errorf("PolicyLines echoed %q:\n%s", s, joined)
		}
	}
}

// The sentences are written for a person: no hedging, no em dash, no words to the model.
func TestPolicyLinesWording(t *testing.T) {
	var all []string
	for _, l := range outcomeLines {
		all = append(all, l)
	}
	for _, f := range countLines {
		all = append(all, f(turn.Counters{FailStreak: 3, RepeatCount: 2}))
	}
	all = append(all, lineUnknownTool, lineToolPlain, lineNoFlags, lineToolRan, lineUnknownReason, ingestsWords, interactWords, specUnnamed, convPrivateWords, convUntrustedWords)
	all = append(all, flagsBeforeWords[:]...)
	all = append(all, flagsSetWords[:]...)
	for _, words := range []map[string]string{readsWords, egressWords, effectWords, spendsWords} {
		for _, w := range words {
			all = append(all, w)
		}
	}
	for _, s := range all {
		lower := " " + strings.ToLower(s) + " "
		for _, banned := range []string{" should ", " may ", " might ", " could ", "tell the user", "\u2014"} {
			if strings.Contains(lower, banned) {
				t.Errorf("sentence %q holds %q", s, banned)
			}
		}
	}
	if got := times(1); got != "1 time" {
		t.Errorf("times(1) = %q", got)
	}
}
