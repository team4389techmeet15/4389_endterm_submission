package turntrace

import (
	"strconv"
	"strings"

	"accesslayer/internal/turn"
)

// The sentences of PolicyLines. Each is fixed text; only a counter is formatted into one.
const (
	lineUnknownTool   = "The model called a tool that is not in the tool list."
	lineToolPlain     = "This tool reads no private data, sends nothing off this computer and changes nothing."
	lineNoFlags       = "Before this call, none of the turn's flags was set."
	lineToolRan       = "Every check passed and the tool ran."
	lineUnknownReason = "The call stopped at a check that this view does not describe."
)

// The words for what a tool declares, by field and value. A value outside these lists reads
// as specUnnamed.
var (
	readsWords  = map[string]string{"nothing": "", "private": "reads your private data"}
	egressWords = map[string]string{"none": "", "resolved": "sends values that the app resolved to a service you set up", "free_text": "sends text that the model wrote off this computer", "url": "requests a web page", "service": "sends values that the app built to a fixed outside service"}
	effectWords = map[string]string{"none": "", "draft": "saves a draft for your review", "permission": "asks your wallet for a permission", "local_write": "changes data saved on this computer"}
	spendsWords = map[string]string{"none": "", "x402_budget": "pays from the x402 budget"}
)

const (
	ingestsWords  = "can return outside text (a web page or document)"
	interactWords = "asks you a question"
	specUnnamed   = "has an ability that this view does not name"
)

// diagnoseWords is the phrase of turn.FlagsTrace.Diagnose. The engine sets that flag when the
// turn starts, so no call sets it.
const diagnoseWords = "the turn was a follow-up to a reverted payment, in which only tools that read can run"

// Flag phrases, in the order of turn.FlagsTrace.
var (
	flagsBeforeWords = [6]string{"outside text was in the turn", "a web tool had run", "a tool had read your private data", "a draft was saved", "drafts were off for the turn", diagnoseWords}
	flagsSetWords    = [6]string{"outside text entered the turn", "a web tool ran", "a tool read your private data", "a draft was saved", "drafts were turned off for the rest of the turn", diagnoseWords}
)

// outcomeLines holds the sentence for each code of a guard, the schema test or Decide.
// tool_paused and repeated_call take a count and are in countLines instead.
var outcomeLines = map[string]string{
	turn.CodeBudgetEnded:           "The call did not run because the turn had used up its steps, tool calls or time.",
	turn.CodeTooManyCalls:          "The call did not run because the model asked for more calls in one step than the limit allows.",
	turn.CodeUnknownTool:           "The call did not run because no tool has that name.",
	turn.CodeEffectWithInteractive: "The call did not run because an action with an effect cannot share a step with a question for you.",
	turn.CodeOneEffect:             "The call did not run because only one action with an effect runs in each step.",
	turn.CodeOneInteractive:        "The call did not run because only one question for you runs in each step.",
	turn.CodeInvalidArguments:      "The call did not run because its arguments did not match the tool's schema.",
	turn.CodePageTextInTurn:        "The policy refused the call because outside text was already in this turn, and no draft, permission or saved change is made after that.",
	turn.CodeDraftsOffInTurn:       "The policy refused the call because an earlier draft in this turn was refused for safety, which turns drafts off for the turn.",
	turn.CodeSearchNotFirst:        "The policy refused the call because a web search runs only before any web tool or private read in a turn.",
	turn.CodeDraftInTurn:           "The policy refused the call because this turn saved a draft, and a turn with a draft reads no outside text.",
	turn.CodeExplainOnly:           "The policy refused the call because Explain only mode is on for this conversation, and tools with effects do not run in it.",
	turn.CodeQuestionDraft:         "The policy refused the call because this turn already saved a draft, so it cannot pause for a question.",
	turn.CodeQuestionPage:          "The policy refused the call because outside text entered this turn, so it cannot pause for a question.",
	turn.CodeEventTurn:             "The policy refused the call because a settlement follow-up turn does not allow this tool.",
	turn.CodeTrifectaEgress:        "The policy refused the call because this conversation already read both private data and outside text, so web searches and untrusted links are blocked.",
	turn.CodeUntrustedWrite:        "The policy refused the call because outside text entered this conversation, so saved local changes are blocked in it.",
	turn.CodeUntrustedPermission:   "The policy refused the call because a permission request cannot use a value from an untrusted source.",
	turn.CodeRecipientNotInRequest: "The policy refused the call because the draft used a recipient from an earlier message while another contact or address appeared in this message.",
}

// countLines holds the sentences that name a counter of the trace.
var countLines = map[string]func(turn.Counters) string{
	turn.CodeToolPaused: func(c turn.Counters) string {
		return "The call did not run because this tool failed or was refused " + times(c.FailStreak) + " in a row, so it is paused for the rest of the turn."
	},
	turn.CodeRepeatedCall: func(c turn.Counters) string {
		return "The call did not run because the same call had already run " + times(c.RepeatCount) + " with the same result."
	},
}

// PolicyLines returns fixed sentences that explain one call's trace to a person:
// what the tool can do, what the turn's flags were, which gate decided and why,
// and which flags the call set.
func PolicyLines(p turn.PolicyTrace) []string {
	var lines []string
	if !p.Known || p.Spec == nil {
		lines = append(lines, lineUnknownTool)
	} else {
		lines = append(lines, specLine(*p.Spec))
	}
	if p.Policy != nil {
		if set := flagWords(p.Policy.FlagsBefore, flagsBeforeWords, nil); len(set) > 0 {
			lines = append(lines, "Before this call, "+joinWords(set)+".")
		} else {
			lines = append(lines, lineNoFlags)
		}
	}
	lines = append(lines, outcomeLine(p))
	if p.Policy != nil {
		if set := flagWords(p.FlagsAfter, flagsSetWords, &p.Policy.FlagsBefore); len(set) > 0 {
			lines = append(lines, "With this call, "+joinWords(set)+".")
		}
	}
	return lines
}

func specLine(s turn.SpecTrace) string {
	var parts []string
	unnamed := false
	add := func(words map[string]string, value string) {
		switch w, ok := words[value]; {
		case !ok:
			unnamed = true
		case w != "":
			parts = append(parts, w)
		}
	}
	add(readsWords, s.Reads)
	if s.Ingests {
		parts = append(parts, ingestsWords)
	}
	add(egressWords, s.Egress)
	add(effectWords, s.Effect)
	add(spendsWords, s.Spends)
	if s.Interactive {
		parts = append(parts, interactWords)
	}
	if unnamed {
		parts = append(parts, specUnnamed)
	}
	if len(parts) == 0 {
		return lineToolPlain
	}
	return "This tool " + joinWords(parts) + "."
}

func outcomeLine(p turn.PolicyTrace) string {
	code := p.Rule
	switch p.Gate {
	case turn.GateTool:
		if p.Ran {
			return lineToolRan
		}
	case turn.GatePolicy:
		if code == "" && p.Policy != nil {
			code = p.Policy.Code
		}
	case turn.GateGuard, turn.GateSchema:
	default:
		return lineUnknownReason
	}
	if line, ok := outcomeLines[code]; ok {
		return line
	}
	if line, ok := countLines[code]; ok {
		return line(p.Counters)
	}
	return lineUnknownReason
}

// Phrases for sticky conversation-level flags carried from earlier turns.
const (
	convPrivateWords   = "private data was read in an earlier turn"
	convUntrustedWords = "outside text entered an earlier turn"
)

// flagWords returns the phrase of each flag set in f and, when before is given, not set in
// before. Sticky conversation flags appear in the before-call summary when not already
// implied by the current turn's flags.
func flagWords(f turn.FlagsTrace, words [6]string, before *turn.FlagsTrace) []string {
	set := [6]bool{f.PageText, f.WebCall, f.PrivateRead, f.Drafted, f.DraftsOff, f.Diagnose}
	var was [6]bool
	if before != nil {
		was = [6]bool{before.PageText, before.WebCall, before.PrivateRead, before.Drafted, before.DraftsOff, before.Diagnose}
	}
	var out []string
	for i := range set {
		if set[i] && !was[i] {
			out = append(out, words[i])
		}
	}
	if before == nil {
		if f.ConvPrivate && !f.PrivateRead {
			out = append(out, convPrivateWords)
		}
		if f.ConvUntrusted && !f.PageText {
			out = append(out, convUntrustedWords)
		}
	}
	return out
}

func joinWords(parts []string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

func times(n int) string {
	if n == 1 {
		return "1 time"
	}
	return strconv.Itoa(n) + " times"
}
