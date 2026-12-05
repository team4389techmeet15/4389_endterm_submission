// Package turn runs one chat turn: it projects the conversation into a model request,
// drives bounded model and tool steps, answers every tool call with a result under one
// policy, and persists every step. It makes no network calls; the caller supplies the
// model step.
package turn

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

//go:embed system.txt
var systemPrompt string

// SystemPrompt returns the embedded system prompt, the same bytes on every step and turn.
func SystemPrompt() string { return systemPrompt }

// ConfigHash identifies what shapes every request of a turn: the system prompt, the
// catalog, the tool wire and the DA-11 destination fingerprint, each length-prefixed.
func ConfigHash(system string, cat Catalog, wire, destinationFingerprint string) (string, error) {
	catBytes, err := cat.Bytes()
	if err != nil {
		return "", err
	}
	return ConfigHashOf(system, catBytes, wire, destinationFingerprint), nil
}

// ConfigHashOf is ConfigHash over catalog bytes as Catalog.Bytes encodes them, such as the
// catalog_json of a config snapshot, so a reader can check a snapshot against its key.
func ConfigHashOf(system string, catalogBytes []byte, wire, destinationFingerprint string) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(system), catalogBytes, []byte(wire), []byte(destinationFingerprint)} {
		_, _ = fmt.Fprintf(h, "%d:", len(part))
		_, _ = h.Write(part)
		_, _ = h.Write([]byte{'|'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Prior is an earlier turn as replay sees it: its stored rows, which replay never screens
// or rewrites again.
type Prior struct {
	// TurnSeq is the turn's turn_seq in the conversation, from which Project derives the
	// IDs of its calls.
	TurnSeq int
	// Events are the model texts of the app events that the turn's user message carries
	// before its text, in order.
	Events []string
	// UserText is the screened user text.
	UserText string
	// Environment is the [Environment] block stored with the turn, or empty for a turn
	// recorded before the block was stored.
	Environment string
	// AssistantText is the assistant message: the text of each step that called tools, then
	// the final text, joined and already through the reply screen.
	AssistantText string
	// Steps are the turn's stored steps in order.
	Steps   []store.TurnStep
	Tainted bool
	State   store.TurnState
}

// Priors returns recorded turns as Project replays them, in the order given, exactly as
// stored: the events each turn carries (CarriedEvents), screened user text, environment
// block, steps and assistant text. recorded starts at the conversation's first turn, and
// events are the conversation's events in the order Go recorded them. steps loads the stored
// steps of one turn. It is called only for a turn that replays its steps, so the page text of
// a tainted or unfinished turn is never loaded. The app and the offline replay both build the
// history of a turn with it.
func Priors(recorded []store.TurnRecord, events []store.Event, steps func(turnID string) ([]store.TurnStep, error)) ([]Prior, error) {
	return PriorsAfter(recorded, events, steps, 0)
}

// PriorsAfter is Priors for the turns after turn_seq afterSeq, which a conversation context
// covers: recorded starts at the first turn after it, and that turn carries the events
// written since turn afterSeq started.
func PriorsAfter(recorded []store.TurnRecord, events []store.Event, steps func(turnID string) ([]store.TurnStep, error), afterSeq int) ([]Prior, error) {
	prior := make([]Prior, 0, len(recorded))
	prevSeq := afterSeq
	for _, r := range recorded {
		var st []store.TurnStep
		if ReplaysSteps(r.State, r.Tainted) {
			var err error
			if st, err = steps(r.ID); err != nil {
				return nil, err
			}
		}
		prior = append(prior, Prior{
			TurnSeq:       r.TurnSeq,
			Events:        CarriedEvents(events, prevSeq, r.TurnSeq),
			UserText:      r.ScreenedUserText,
			Environment:   r.Environment,
			AssistantText: r.AssistantText,
			Steps:         st,
			Tainted:       r.Tainted,
			State:         r.State,
		})
		prevSeq = r.TurnSeq
	}
	return prior, nil
}

// Carries reports whether the turn with turn_seq seq carries event e. prevSeq is the turn_seq
// of the turn before it in the conversation, or 0 for the first turn. The turn carries each
// event written after the turn before it started and before it started itself.
// store.StartTurnEvents reads the same rule in SQL for the turn that starts.
func Carries(e store.Event, prevSeq, seq int) bool {
	return e.AfterTurnSeq >= prevSeq && e.AfterTurnSeq < seq
}

// CarriedEvents returns the model texts of the events that the turn with turn_seq seq carries
// (Carries), in the order of events, or nil for none.
func CarriedEvents(events []store.Event, prevSeq, seq int) []string {
	var out []string
	for _, e := range events {
		if Carries(e, prevSeq, seq) {
			out = append(out, e.ModelText)
		}
	}
	return out
}

// Current is the running turn as replay sees it.
type Current struct {
	// TurnSeq is the turn's turn_seq in the conversation, as on Prior.
	TurnSeq int
	// Events are the app events the turn's user message carries, as on Prior.
	Events   []string
	UserText string
	// Environment is the turn's [Environment] block, stored with the turn.
	Environment string
	Steps       []store.TurnStep
	// Notice is an engine notice after the steps, such as the end of a budget.
	Notice string
	// ConversationContext is the conversation context block that stands for the turns before prior
	// (store.ConversationContext.Text), or empty. It opens the first user message.
	ConversationContext string
}

// ContextProjector rewrites the replay view of the history before Project builds the
// request. It receives copies, so it cannot change stored history or the running turn.
type ContextProjector func(prior []Prior, cur Current) ([]Prior, Current)

// MaskedHandle replaces every handle in assistant text of a tainted turn on replay.
const MaskedHandle = "[external]"

// Assistant lines that close the replay of an earlier turn that has no final text, by how
// it ended. Without one, two user messages would follow each other, and the model could not
// tell that the request went unanswered.
const (
	EndedStopped     = "This request was stopped before it was answered."
	EndedFailed      = "This request failed before it was answered."
	EndedInterrupted = "This request was interrupted before it was answered."
	EndedNoText      = "This request ended without an answer in words."
)

// CodeResultNotRecorded is the code of the error result that replay gives a call of an
// earlier turn that has no stored result. The call may have run: the user can stop a turn
// while a tool runs, and a result that fails the privacy screen is not stored.
const CodeResultNotRecorded = "result_not_recorded"

// unrecordedResult is the result JSON replay gives a call with no stored result.
var unrecordedResult = func() json.RawMessage {
	b, err := json.Marshal(Fail(CodeResultNotRecorded, RetryNever, "No result was recorded for this call. It may have run."))
	if err != nil {
		panic(err)
	}
	return b
}()

// handlePattern must stay identical to vault.ModelHandlePattern (verified by test in internal/app,
// because archtest keeps internal/turn isolated from internal/privacy/vault).
const handlePattern = `(?i)\[\s*(?:MY_WALLET|(?:EXT_)?(?:ZK_ADDR|ADDR|CONTACT|TX|URL|AMT|WALLET|PERSON|EMAIL|PHONE|STREET|ACCOUNT|ORDER)_[A-Z0-9_]+|NAME_[A-Z0-9_]+)\s*\]`

// HandlePattern returns the handle regex pattern used by Project for tainted replay masking.
func HandlePattern() string { return handlePattern }

// handleRe matches every handle shape the vault issues, and the [NAME_N] handles of ENS
// names, in any case and with inner spaces, as the reply screen recognises them.
var handleRe = regexp.MustCompile(handlePattern)

// Project builds the request for the next model step. It is pure. A non-nil projector
// rewrites copies of the history after Project gives every call its request ID and drops
// what an earlier turn must not replay.
//
// Each turn starts with one user message, so roles keep alternating: each app event recorded
// since the turn before it in its own block, then the screened user text, then its
// environment block. The current turn then replays its steps. An earlier turn replays its steps and
// its final text, or one of the Ended lines when it has none. A turn's messages are the
// same bytes in its own requests and in every later replay, so the last request of turn N
// is a prefix of the first request of turn N+1.
//
// Two kinds of earlier turn replay without steps. A tainted turn holds page text, which
// must not reach a later turn, so it replays its assistant text alone with every handle
// replaced by MaskedHandle. A turn that never finished (running or interrupted) never
// recorded its taint, and its text never went through the reply screen as a whole, so it
// replays only its user message and EndedInterrupted.
func Project(system string, cat Catalog, prior []Prior, cur Current, projector ContextProjector, modelID string, stream bool) model.Request {
	// The safe view comes first, so no page text reaches the projector and no flag it
	// changes can bring a trace or an unmasked handle back.
	view := make([]Prior, len(prior))
	for i, p := range prior {
		switch {
		case ReplaysSteps(p.State, p.Tainted):
			p.Steps = requestSteps(p.Steps, p.TurnSeq)
		case finished(p.State):
			p.Steps, p.AssistantText = nil, handleRe.ReplaceAllLiteralString(p.AssistantText, MaskedHandle)
		default:
			p.Steps, p.AssistantText = nil, ""
		}
		view[i] = p
	}
	cur.Steps = requestSteps(cur.Steps, cur.TurnSeq)
	if projector != nil {
		view, cur = projector(view, cur)
	}
	history := make([]model.Message, 0, 3*len(view)+1+len(cur.Steps))
	for _, p := range view {
		history = appendPrior(history, p)
	}
	priorMessages := len(history)
	history = append(history, model.Message{Role: model.RoleUser, Text: userMessage(cur.Events, cur.UserText, cur.Environment)})
	// The conversation context opens the request, so it stays in the cached prefix until the next
	// compaction writes a new one.
	if cur.ConversationContext != "" {
		history[0].Text = cur.ConversationContext + "\n\n" + history[0].Text
	}
	history = appendSteps(history, cur.Steps)
	// The notice is not stored, so the last request of a turn that ran out of budget is not
	// a prefix of the next turn's request: the one known break in prefix stability.
	if cur.Notice != "" {
		history = append(history, model.Message{Role: model.RoleUser, Text: cur.Notice})
	}
	return model.Request{
		ModelID:       modelID,
		System:        system,
		History:       history,
		Catalog:       cat.Model(),
		Stream:        stream,
		PriorMessages: priorMessages,
	}
}

// userMessage joins the parts of a turn's user message that are not empty: its events, the
// user text and the environment block.
func userMessage(events []string, text, environment string) string {
	parts := make([]string, 0, len(events)+2)
	for _, part := range append(events[:len(events):len(events)], text, environment) {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n\n")
}

// appendPrior replays one earlier turn.
func appendPrior(history []model.Message, p Prior) []model.Message {
	history = append(history, model.Message{Role: model.RoleUser, Text: userMessage(p.Events, p.UserText, p.Environment)})
	var text string
	switch {
	case !finished(p.State):
	case p.Tainted:
		text = handleRe.ReplaceAllLiteralString(p.AssistantText, MaskedHandle)
	default:
		history = appendSteps(history, p.Steps)
		text = finalText(p.AssistantText, p.Steps)
	}
	if strings.TrimSpace(text) == "" {
		// A turn that asked the user ends on its question's call and result; the next turn
		// carries the answer.
		if p.State == store.TurnAwaitingUser && !p.Tainted {
			return history
		}
		text = endedLine(p.State)
	}
	return append(history, model.Message{Role: model.RoleAssistant, Text: text})
}

// ReplaysSteps reports whether an earlier turn replays its steps: only a finished turn that
// recorded no page text does. A caller need not load the steps of any other turn.
func ReplaysSteps(state store.TurnState, tainted bool) bool {
	return finished(state) && !tainted
}

// finished reports whether a turn reached a final state, which records its taint and its
// screened text. Any other state counts as interrupted.
func finished(state store.TurnState) bool {
	switch state {
	case store.TurnAnswered, store.TurnProposed, store.TurnAwaitingUser, store.TurnRefused, store.TurnStopped, store.TurnFailed:
		return true
	}
	return false
}

func endedLine(state store.TurnState) string {
	switch {
	case state == store.TurnStopped:
		return EndedStopped
	case state == store.TurnFailed:
		return EndedFailed
	case !finished(state):
		return EndedInterrupted
	}
	return EndedNoText
}

// finalText is the text the model wrote after its last step with calls. The engine stores
// the assistant message as the text of each step that called tools, then the final text,
// joined by stepSeparator; the step texts replay with their steps.
func finalText(assistant string, steps []store.TurnStep) string {
	var kept []string
	for _, st := range steps {
		if st.Kind == store.StepModel && len(st.Calls) > 0 && st.Text != "" {
			kept = append(kept, st.Text)
		}
	}
	prefix := strings.Join(kept, stepSeparator)
	switch {
	case prefix == "":
		return assistant
	case assistant == prefix:
		return ""
	case strings.HasPrefix(assistant, prefix+stepSeparator):
		return assistant[len(prefix)+len(stepSeparator):]
	}
	return assistant
}

// appendSteps replays steps already in request form (requestSteps): each model step that
// called tools as its text and its calls, then one tool message for each call, in call
// order. A call with no stored result gets unrecordedResult, so every call has exactly one
// result and no result stands without its call. A call the wire cannot carry (no ID or
// name, or arguments that are not JSON) is left out with its result.
func appendSteps(history []model.Message, steps []store.TurnStep) []model.Message {
	results := make(map[string]json.RawMessage)
	for _, st := range steps {
		if st.Kind == store.StepTool && st.CallID != "" && st.ResultJSON != "" {
			if _, dup := results[st.CallID]; !dup {
				results[st.CallID] = json.RawMessage(st.ResultJSON)
			}
		}
	}
	seen := make(map[string]bool)
	for _, st := range steps {
		if st.Kind != store.StepModel && st.Kind != store.StepRepair {
			continue
		}
		var calls []model.Call
		for _, c := range st.Calls {
			if c.ID == "" || c.Name == "" || seen[c.ID] || !json.Valid(c.Args) {
				continue
			}
			seen[c.ID] = true
			calls = append(calls, model.Call{ID: c.ID, Name: c.Name, Args: c.Args})
		}
		if len(calls) == 0 {
			continue
		}
		history = append(history, model.Message{Role: model.RoleAssistant, Text: st.Text, Calls: calls})
		for _, c := range calls {
			res, ok := results[c.ID]
			if !ok {
				res = unrecordedResult
			}
			history = append(history, model.Message{Role: model.RoleTool, CallID: c.ID, Result: res})
		}
	}
	return history
}

// callID is the ID a call carries in every request: t, the turn's turn_seq, an underscore,
// then the ID the engine stored, such as t3_call_1. The engine numbers calls from call_1 in
// each turn, so the prefix keeps IDs apart across turns, and a call keeps its ID from its
// own turn's requests to every later replay.
func callID(turnSeq int, id string) string {
	return "t" + strconv.Itoa(turnSeq) + "_" + id
}

// requestSteps copies steps into the form every request carries: each call ID through
// callID, and each call's arguments in the form the store writes them, so the running turn
// and its later replays send the same bytes. Stored steps stay as they are, and the copy
// shares no slice with them.
func requestSteps(steps []store.TurnStep, turnSeq int) []store.TurnStep {
	if steps == nil {
		return nil
	}
	out := make([]store.TurnStep, len(steps))
	for i, st := range steps {
		if st.CallID != "" {
			st.CallID = callID(turnSeq, st.CallID)
		}
		if st.Calls != nil {
			calls := make([]store.StepCall, len(st.Calls))
			for j, c := range st.Calls {
				if c.ID != "" {
					c.ID = callID(turnSeq, c.ID)
				}
				c.Args = storedArgs(c.Args)
				calls[j] = c
			}
			st.Calls = calls
		}
		out[i] = st
	}
	return out
}

// storedArgs is args as FinishStep writes them: json.Marshal compacts a RawMessage and
// escapes HTML characters, and writes null for none. The engine keeps the model's bytes in
// memory, so without this a call could replay with other bytes than its own turn sent.
// Arguments that are not JSON stay as they are, and appendSteps leaves that call out.
func storedArgs(args json.RawMessage) json.RawMessage {
	b, err := json.Marshal(args)
	if err != nil {
		return bytes.Clone(args)
	}
	return b
}
