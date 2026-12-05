package turn

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"

	"accesslayer/internal/store"
)

// Compaction runs only on the provider's own limits: when the prompt size the provider
// reported reaches nearWindowPercent of a known context window, again only after a prompt
// fell back below it, and when the provider refuses a prompt as too long. Go never estimates
// tokens. A conversation's compaction carries into its next turn (CompactionState), so the
// next turn starts from the same compacted view instead of replaying everything again.
const nearWindowPercent = 85

// CompactionState is how far a conversation's earlier turns are compacted: which earlier
// turns are left out, by turn_seq, and whether earlier turns' tool results replay as stubs.
// A turn starts from its conversation's state and reports the state it ended with
// (Turn.Compaction, Final.Compaction); the state only grows. Dropped turns are named, not
// counted: which turns may be dropped changes when a newer turn becomes the latest proposed
// or awaiting turn, and a count would then pick a different turn and change the prefix.
type CompactionState struct {
	// Dropped lists the turn_seq of each dropped earlier turn, ascending.
	Dropped    []int `json:"dropped,omitempty"`
	StubPriors bool  `json:"stub_priors,omitempty"`
}

// Merge is the union of two states.
func (s CompactionState) Merge(o CompactionState) CompactionState {
	return CompactionState{Dropped: unionSeqs(s.Dropped, o.Dropped), StubPriors: s.StubPriors || o.StubPriors}
}

// Equal reports whether two states are the same.
func (s CompactionState) Equal(o CompactionState) bool {
	return s.StubPriors == o.StubPriors && slices.Equal(unionSeqs(s.Dropped, nil), unionSeqs(o.Dropped, nil))
}

// IsZero reports whether the state compacts nothing.
func (s CompactionState) IsZero() bool { return !s.StubPriors && len(s.Dropped) == 0 }

func unionSeqs(a, b []int) []int {
	out := append(append([]int{}, a...), b...)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

// compactionFrom is the starting compaction of a turn whose conversation is at s.
func compactionFrom(s CompactionState) compaction {
	c := compaction{dropped: unionSeqs(s.Dropped, nil)}
	if !s.IsZero() {
		c.count = 1
	}
	return c
}

// state is the conversation's compaction after this turn.
func (c compaction) state() CompactionState {
	return CompactionState{Dropped: unionSeqs(c.dropped, nil), StubPriors: c.count > 0}
}

// compactedMessage is the fixed text of a stubbed tool result.
const compactedMessage = "This result was removed to fit the model's context. Call the tool again if you need it; a [PAGE_N] page stays readable with web_read_page."

// droppedTurnsNote is the fixed text that replaces dropped earlier turns.
const droppedTurnsNote = "[Context note: %d earlier turns of this chat were removed to fit the model's context. Pages read in this chat stay readable with web_read_page.]"

// stubKeys are the result data fields a stub keeps: handles and positions, which hold no
// page text, so the model can read the same content again.
var stubKeys = []string{"page", "section", "offset", "next_offset", "url_ref"}

// compaction is how far the replay view of a turn is compacted. It only grows, so every
// request after a compaction starts with the same bytes until the next compaction.
type compaction struct {
	// count is the number of compactions so far.
	count int
	// stubThrough is the number of leading current-turn steps whose tool results replay as
	// stubs. Every tool result of an earlier turn replays as a stub once count > 0.
	stubThrough int
	// dropped is the turn_seq of each earlier turn left out.
	dropped []int
}

// advance compacts one more time, in one block: it stubs every earlier turn's tool results
// and every current tool result before the latest model step that called tools (its results
// are the ones the model has not read yet), and drops the older half of the earlier turns
// that can still be dropped, or all of them when all is set. It reports whether the replay
// view changed.
func (c *compaction) advance(steps []store.TurnStep, prior []Prior, all bool) bool {
	before := *c
	c.count++
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Kind == store.StepModel && len(steps[i].Calls) > 0 {
			c.stubThrough = max(c.stubThrough, i)
			break
		}
	}
	// Candidates are the droppable turns not dropped yet, oldest first. A turn once dropped
	// stays dropped, so the replay never grows back and its prefix stays the same.
	var candidates []int
	for _, i := range droppablePriors(prior) {
		if !slices.Contains(c.dropped, prior[i].TurnSeq) {
			candidates = append(candidates, prior[i].TurnSeq)
		}
	}
	n := (len(candidates) + 1) / 2
	if all {
		n = len(candidates)
	}
	c.dropped = unionSeqs(before.dropped, candidates[:n])
	stubbedNow := hasStubbableSteps(steps, before.stubThrough, c.stubThrough)
	if before.count > 0 && !stubbedNow && len(c.dropped) == len(before.dropped) {
		// Nothing more to compact: keep the view, and its prefix, as it was.
		*c = before
		return false
	}
	if before.count == 0 && !stubbedNow && len(c.dropped) == 0 && !priorResults(prior) {
		*c = before
		return false
	}
	return true
}

// hasStubbableSteps reports whether any tool step in steps[from:to] changes when stubbed.
func hasStubbableSteps(steps []store.TurnStep, from, to int) bool {
	if from < 0 {
		from = 0
	}
	if to > len(steps) {
		to = len(steps)
	}
	for i := from; i < to; i++ {
		if steps[i].Kind == store.StepTool && steps[i].ResultJSON != "" && stubResult(steps[i].ResultJSON) != steps[i].ResultJSON {
			return true
		}
	}
	return false
}

// priorResults reports whether any earlier turn replays a tool result that stubbing would
// actually shorten. A turn that replays only its final text (ReplaysSteps) or holds only
// preserved ask_user answers has no result to stub.
func priorResults(prior []Prior) bool {
	for _, p := range prior {
		if !ReplaysSteps(p.State, p.Tainted) {
			continue
		}
		for _, st := range p.Steps {
			if st.Kind == store.StepTool && st.ResultJSON != "" && stubResult(st.ResultJSON) != st.ResultJSON {
				return true
			}
		}
	}
	return false
}

// droppablePriors returns the indexes of the earlier turns compaction may drop, oldest
// first. It never drops the latest proposed turn, whose text is the proposal note of the
// active draft, or the latest turn awaiting the user, whose text is the pending question.
func droppablePriors(prior []Prior) []int {
	keep := map[int]bool{}
	for _, state := range []store.TurnState{store.TurnProposed, store.TurnAwaitingUser} {
		for i := len(prior) - 1; i >= 0; i-- {
			if prior[i].State == state {
				keep[i] = true
				break
			}
		}
	}
	var out []int
	for i := range prior {
		if !keep[i] {
			out = append(out, i)
		}
	}
	return out
}

// apply returns the replay view of prior and cur under c. It works on copies; stored history
// is never changed. The current user message, its environment block and the newest results
// always stay.
func (c compaction) apply(prior []Prior, cur Current) ([]Prior, Current) {
	if c.count == 0 {
		return prior, cur
	}
	view := make([]Prior, 0, len(prior))
	drop := map[int]bool{}
	for i, p := range prior {
		if slices.Contains(c.dropped, p.TurnSeq) {
			drop[i] = true
		}
	}
	for i, p := range prior {
		if drop[i] {
			continue
		}
		p.Steps = stubSteps(p.Steps, len(p.Steps))
		view = append(view, p)
	}
	cur.Steps = stubSteps(cur.Steps, c.stubThrough)
	if len(drop) == 0 {
		return view, cur
	}
	// The note joins the first replayed user message, so roles still alternate. The app
	// events the dropped turns carried (a payment confirmed or reverted, a question answered)
	// stay: Go wrote them, they are short, and the model must not forget a settled payment.
	note := fmt.Sprintf(droppedTurnsNote, len(drop))
	var events []string
	for i, p := range prior {
		if drop[i] {
			events = append(events, p.Events...)
		}
	}
	if len(view) > 0 {
		view[0].UserText = note + "\n\n" + view[0].UserText
		view[0].Events = append(events, view[0].Events...)
		return view, cur
	}
	cur.UserText = note + "\n\n" + cur.UserText
	cur.Events = append(events, cur.Events...)
	return view, cur
}

// stubSteps returns a copy of steps whose tool results among the first n replay as stubs.
func stubSteps(steps []store.TurnStep, n int) []store.TurnStep {
	if n <= 0 || len(steps) == 0 {
		return steps
	}
	out := make([]store.TurnStep, len(steps))
	copy(out, steps)
	for i := 0; i < n && i < len(out); i++ {
		if out[i].Kind == store.StepTool && out[i].ResultJSON != "" {
			out[i].ResultJSON = stubResult(out[i].ResultJSON)
		}
	}
	return out
}

// stubResult is the stub of one stored tool result: its status and code, the fixed
// message, and the handle and position fields of its data. Short ask_user answers
// (status ok with a single-key data object holding "answer" or "answer_in") and empty-data
// user declines stay intact so compaction never erases the user's answer before the answer
// turn reads it.
func stubResult(resultJSON string) string {
	var res Result
	if err := json.Unmarshal([]byte(resultJSON), &res); err != nil {
		res = Result{Status: StatusOK}
	}
	trimmedData := bytes.TrimSpace(res.Data)
	if res.Status == StatusDeclined && len(trimmedData) == 0 {
		return resultJSON
	}
	kept := map[string]json.RawMessage{"compacted": json.RawMessage("true")}
	if len(trimmedData) > 0 && trimmedData[0] == '{' {
		var data map[string]json.RawMessage
		if json.Unmarshal(trimmedData, &data) == nil {
			if res.Status == StatusOK && len(data) == 1 {
				if _, hasAnswer := data["answer"]; hasAnswer {
					return resultJSON
				}
				if _, hasAnswerIn := data["answer_in"]; hasAnswerIn {
					return resultJSON
				}
			}
			for _, k := range stubKeys {
				if v, ok := data[k]; ok {
					kept[k] = v
				}
			}
		}
	}
	data, _ := json.Marshal(kept)
	stub, _ := json.Marshal(Result{Status: res.Status, Code: res.Code, Message: compactedMessage, Data: data})
	return string(stub)
}

// observePromptTokens updates near-window compaction state from one step's reported prompt
// token count, matching Engine.modelStep.
func observePromptTokens(window, promptTokens int, nearCompacted, compactNext *bool) {
	if window <= 0 || promptTokens <= 0 {
		return
	}
	near := promptTokens*100 >= window*nearWindowPercent
	switch {
	case near && !*nearCompacted:
		*compactNext = true
	case !near:
		*nearCompacted = false
	}
}

// CompactionReplay reproduces the engine's compaction view across the recorded model steps
// of one turn, so offline replay projects the same request bytes the engine sent.
type CompactionReplay struct {
	c             compaction
	window        int
	compactNext   bool
	nearCompacted bool
}

// NewCompactionReplay starts replay compaction tracking from a turn's stored starting
// compaction state and context window.
func NewCompactionReplay(start CompactionState, window int) *CompactionReplay {
	return &CompactionReplay{c: compactionFrom(start), window: window}
}

// BeforeModelStep applies any pending near-window compaction before projecting a model step
// whose completed earlier steps are stepsBefore, and returns the ContextProjector to pass to
// Project (or nil while uncompacted).
func (r *CompactionReplay) BeforeModelStep(stepsBefore []store.TurnStep, prior []Prior) ContextProjector {
	if r.compactNext {
		_ = r.c.advance(stepsBefore, prior, false)
		r.compactNext, r.nearCompacted = false, true
	}
	if r.c.count == 0 {
		return nil
	}
	c := r.c
	return c.apply
}

// AfterModelStep updates replay compaction state from one recorded model step. When
// contextRefused is true (an error model step retried by a later model step in the same
// turn), it updates the tracked window if discoveredWindow > 0 and applies the full
// compaction retry that Engine.drive runs on ErrContextLength.
func (r *CompactionReplay) AfterModelStep(st store.TurnStep, stepsBefore []store.TurnStep, prior []Prior, contextRefused bool, discoveredWindow int) {
	observePromptTokens(r.window, st.PromptTokens, &r.nearCompacted, &r.compactNext)
	if contextRefused {
		if discoveredWindow > 0 {
			r.window = discoveredWindow
		}
		_ = r.c.advance(stepsBefore, prior, true)
	}
}
