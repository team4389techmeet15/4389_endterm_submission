package turntrace

import (
	"accesslayer/internal/model"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

const (
	// The limits of the token rule (spec 2.2 rule 7). The digit limit keeps an exact amount,
	// such as a wei value, from passing as a name.
	maxTokenBytes = 48
	maxHexRun     = 32
	maxDigitRun   = 4
)

// token applies the token rule to a code or a tool name: it is s when s starts with a
// letter and holds at most 48 characters from A-Z, a-z, 0-9 and _, no run of 5 or more
// digits and no run of 32 or more hex digits; "" for ""; and Other for any other string.
func token(s string) string {
	if s == "" {
		return ""
	}
	if len(s) > maxTokenBytes || !isLetter(s[0]) {
		return Other
	}
	hexRun, digitRun := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case '0' <= c && c <= '9':
			digitRun++
		case isLetter(c) || c == '_':
			digitRun = 0
		default:
			return Other
		}
		if '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F' {
			hexRun++
		} else {
			hexRun = 0
		}
		if digitRun > maxDigitRun || hexRun >= maxHexRun {
			return Other
		}
	}
	return s
}

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// closedValue is s when list holds it, "" for "", and Other for any other string.
func closedValue(s string, list map[string]bool) string {
	if s == "" || list[s] {
		return s
	}
	return Other
}

func set(values ...string) map[string]bool {
	m := make(map[string]bool, len(values))
	for _, v := range values {
		m[v] = true
	}
	return m
}

// The closed lists of the values a trace prints. The stored values come from these lists,
// written by Go.
var (
	turnStates = set(string(store.TurnRunning), string(store.TurnAwaitingUser), string(store.TurnAnswered), string(store.TurnProposed),
		string(store.TurnRefused), string(store.TurnStopped), string(store.TurnFailed), string(store.TurnInterrupted))
	stepKinds = set(string(store.StepModel), string(store.StepTool), string(store.StepPause), string(store.StepRepair))
	// The model step outcomes are unexported constants of internal/turn (engine.go); a tool
	// step records the status of its result, or stopped.
	stepOutcomes = set(outcomeReply, outcomeEmpty, outcomeCall, outcomeMalformed, outcomeStopped, outcomeError, outcomeAwaiting,
		string(turn.StatusOK), string(turn.StatusDenied), string(turn.StatusDeclined), string(turn.StatusNotRun))
	resultStatuses = set(string(turn.StatusOK), string(turn.StatusError), string(turn.StatusDenied), string(turn.StatusDeclined), string(turn.StatusNotRun))
	retryHints     = set(string(turn.RetryFixArguments), string(turn.RetryLater), string(turn.RetryNever))
	finishClasses  = set(model.FinishStop, model.FinishLength, model.FinishToolCalls, model.FinishContentFilter, model.FinishOther)
	gates          = set(turn.GateGuard, turn.GateSchema, turn.GatePolicy, turn.GateTool)
	egressOutcomes = set(string(store.EgressOutcomeStarted), string(store.EgressOutcomeOK), string(store.EgressOutcomeFailed),
		string(store.EgressOutcomeCanceled), string(store.EgressOutcomeTimeout))
	// The CHECK lists of turn_diagnostics and config_snapshots (migration 26).
	triggerKinds = set("user", "answer", "event")
	privacyModes = set("hosted_strict", "local_standard", "local_strict")
	wires        = set("native", "json_fallback")
	// The CHECK list of conversation_events.kind (migration 27).
	eventKinds = set(string(store.EventDraftCreated), string(store.EventDraftDiscarded), string(store.EventDraftExpired),
		string(store.EventApproved), string(store.EventNotSent), string(store.EventSubmitted), string(store.EventConfirmed),
		string(store.EventReverted), string(store.EventReplaced), string(store.EventDropped))
)

const (
	outcomeReply     = "reply"
	outcomeEmpty     = "empty"
	outcomeCall      = "call"
	outcomeMalformed = "malformed"
	outcomeStopped   = "stopped"
	outcomeError     = "error"
	// outcomeAwaiting is the tool step of an interactive call that ran and opened its
	// question.
	outcomeAwaiting = "awaiting_user"
)

// Codes that classify a signal (spec Section 5.3).
var (
	harnessCodes = set(turn.CodeHistoryWrite, turn.CodeToolFailed, turn.CodeReplyScreen)
	// modelCodes are the codes of results the engine writes when the model's call broke a
	// rule of the loop or the schema.
	modelCodes = set(turn.CodeInvalidArguments, turn.CodeUnknownTool, turn.CodeRepeatedCall, turn.CodeToolPaused,
		turn.CodeTooManyCalls, turn.CodeOneEffect, turn.CodeEffectWithInteractive, turn.CodeOneInteractive, turn.CodeBudgetEnded)
	decideCodes = set(turn.CodePageTextInTurn, turn.CodeDraftsOffInTurn, turn.CodeSearchNotFirst,
		turn.CodeDraftInTurn, turn.CodeExplainOnly, turn.CodeQuestionDraft, turn.CodeQuestionPage, turn.CodeEventTurn,
		turn.CodeTrifectaEgress, turn.CodeUntrustedWrite, turn.CodeUntrustedPermission, turn.CodeRecipientNotInRequest)
)

// isHash reports whether s is a hex SHA-256 as Go writes it.
func isHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
