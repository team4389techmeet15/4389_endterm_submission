package turn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"accesslayer/internal/model"
	"accesslayer/internal/store"
)

const (
	persistIntervalMs = 250
	noticeCoalesceMs  = 40
	noticeMaxBatch    = 2048
	writeTimeout      = 5 * time.Second
	// lastStepGrace is the time the last step gets after the time budget ends, when the
	// turn sets no CallTimeout.
	lastStepGrace = time.Minute
	// repeatLimit is how many runs of one call with one result the loop guard allows.
	repeatLimit = 2
	// failLimit is how many failed or refused calls to one tool in a row pause it for the turn.
	failLimit = 3
	// stepSeparator joins the text of the steps of a turn.
	stepSeparator = "\n\n"
)

// Budgets of a turn that sets none.
const (
	DefaultMaxModelSteps = 8
	DefaultMaxToolCalls  = 12
)

// Step notice kinds.
const (
	NoticeModel   = "model"
	NoticeTool    = "tool"
	NoticeWaiting = "waiting_local_model"
)

// Model step outcomes recorded in turn_steps.outcome. A tool step records the status of
// its result.
const (
	outcomeReply     = "reply"
	outcomeEmpty     = "empty"
	outcomeCall      = "call"
	outcomeMalformed = "malformed"
	outcomeStopped   = "stopped"
	outcomeError     = "error"
	// outcomeAwaiting is the tool step of an interactive call that opened a question. Its
	// result stays empty until the user answers.
	outcomeAwaiting = "awaiting_user"
)

// Codes of turns the engine ends on its own. Provider failures carry the caller's codes.
const (
	CodeModelInvalid = "MODEL_INVALID"
	CodeHistoryWrite = "HISTORY_WRITE_FAILED"
	CodeReplyScreen  = "REPLY_SCREEN_FAILED"
	CodeToolFailed   = "TOOL_FAILED"
	CodeBudget       = "BUDGET_ENDED"
	// CodeContextFull ends a turn whose prompt the provider refused as too long, after one
	// retry with the history compacted.
	CodeContextFull = "CONTEXT_FULL"
)

// Codes of the results the engine writes itself.
const (
	CodeInvalidArguments      = "invalid_arguments"
	CodeUnknownTool           = "unknown_tool"
	CodeOneEffect             = "one_effect_in_a_step"
	CodeEffectWithInteractive = "effect_with_ask_user"
	CodeOneInteractive        = "one_interactive_in_a_step"
	CodeBudgetEnded           = "budget_ended"
	CodeRepeatedCall          = "repeated_call"
	CodeToolPaused            = "tool_paused"
	CodeTooManyCalls          = "too_many_calls"
	CodeInternal              = "internal"
)

// contextFullMessage is the fixed text a user sees for CodeContextFull.
const contextFullMessage = "This chat no longer fits the model's context, even after older results were removed. Start a new chat to continue."

const budgetNotice = "This turn reached its limit of steps, tool calls or time. Answer the user in words now with what you have. No tool will run."

// BudgetNotice returns the notice that the last model step of a turn whose budget ended
// carries after its steps. No row stores it, so an offline replay of that step adds it.
func BudgetNotice() string { return budgetNotice }

// Store is the persistence the engine needs; *store.Store implements it.
type Store interface {
	AppendStep(ctx context.Context, turnID string, st store.TurnStep) error
	FinishStep(ctx context.Context, turnID string, st store.TurnStep) error
	UpdateMessage(ctx context.Context, id int64, text string, status store.MessageStatus, nowMs int64) error
	FinishTurn(ctx context.Context, f store.TurnFinish) error
}

// StepFunc sends one model step. onText receives display text that already went through
// the stream redactor. Cancellation returns Stopped and no error.
type StepFunc func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error)

// Sink receives the turn's notices.
type Sink interface {
	Delta(text string)
	Step(kind, label string)
}

// Turn is one started turn: its rows exist and its turns row is running.
type Turn struct {
	ID                 string
	AssistantMessageID int64
	ModelID            string
	Stream             bool
	// LocalModel is the canonical host and port of a loopback model server, which serves
	// one request at a time whatever the model or preset. Empty for a hosted model.
	LocalModel string
	// CallTimeout bounds each model call. It starts once the call holds the local model, so
	// waiting for a busy local model does not use it up. Zero means no bound.
	CallTimeout time.Duration
	// TurnTimeout is the time budget. It starts once the first model call holds the model.
	TurnTimeout time.Duration
	// MaxModelSteps and MaxToolCalls are the step and call budgets; zero means the default.
	// When a budget ends, the model gets one last step that runs no tool.
	MaxModelSteps int
	MaxToolCalls  int
	// WebMaxModelSteps and WebMaxToolCalls replace them once page text entered the turn
	// (Flags.PageText), so a web research turn can read a few pages (DA-118). A refused or
	// declined fetch brings no page text and keeps the plain budgets. Zero, or a value below
	// the plain budget, keeps the plain budget.
	WebMaxModelSteps int
	WebMaxToolCalls  int
	Catalog          Catalog
	Prior            []Prior
	// MaxCallsPerStep is how many calls of one step run, in model order; each later call
	// gets a not_run result. Zero means no cap.
	MaxCallsPerStep int
	// Kind is what started the turn; the policy reads it.
	Kind TurnKind
	// Diagnose marks a TurnEvent turn that follows a reverted transaction: it may run tools
	// that only read (Flags.Diagnose).
	Diagnose bool
	// Carry seeds the flags of an answer turn with what the turn that asked carries.
	Carry Carry
	// ConvPrivate and ConvUntrusted seed the conversation's sticky policy flags when the turn
	// starts, as persisted from earlier turns.
	ConvPrivate   bool
	ConvUntrusted bool
	// Events are the model texts of the app events that this turn's user message carries
	// before its text, in order. The app reads them from storage, so every replay sends them
	// again with the same bytes.
	Events []string
	// UserText is the screened user text. An answer turn that the user started with a click
	// has none.
	UserText string
	// TurnSeq is the turn's turn_seq in the conversation, from which Project derives the
	// IDs of its calls in every request.
	TurnSeq int
	// ConversationID keys the last request of the conversation, which the next model step's
	// prefix measurement compares with. Empty measures no prefix.
	ConversationID string
	// Environment is the turn's [Environment] block. The app stores it with the turn, and
	// Project appends it to the user text, so the turn replays later with the same bytes.
	Environment string
	// ContextProjector rewrites copies of the history before each request, after their call
	// IDs are set; nil keeps it as stored.
	ContextProjector ContextProjector
	// ExplainOnly is the conversation's Explain only switch, read when the turn started. A
	// change during the turn applies from the next turn.
	ExplainOnly bool
	// ContextWindow is the model's context window in tokens as the provider stated it, or
	// 0 when it is not known yet. When a step's reported prompt reaches nearWindowPercent of
	// it, the next request is compacted. A context-length refusal can set it during the turn.
	ContextWindow int
	// Compaction is the conversation's compaction when the turn starts, as an earlier turn
	// reported it (Final.Compaction). The turn's requests start from that view.
	Compaction CompactionState
	// OnContextWindow, when set, is called with the window a context-length refusal states
	// during the turn, on the turn's own goroutine before the retry, so the tools can size
	// what they return to it.
	OnContextWindow func(window int)
	// ConversationContext is the conversation context block that stands for the turns
	// before Prior (Current.ConversationContext), or empty.
	ConversationContext string
	// CacheKey is the conversation's prompt-cache key (model.Request.CacheKey).
	CacheKey string
	// SystemPrompt replaces the embedded system prompt when it is not empty. The app leaves
	// it empty. An offline fork sets the prompt that a recorded turn ran with.
	SystemPrompt string
	// ProposalText returns app-built assistant text for a turn that saved a draft: a
	// redacted summary that replay keeps, so a follow-up can refer to the proposal. The turn
	// uses it when the model writes no text after the draft. Nil keeps none.
	ProposalText func() string
	Step         StepFunc
	// ScreenReply screens model text: each completed segment of a stream before it is
	// shown or saved, and the whole reply before it is stored or sent as final.
	ScreenReply func(ctx context.Context, text string) (string, error)
	// Classify maps a model step error to a code and a message that are safe to show.
	Classify func(err error) (code, message string)
	Sink     Sink
}

// Final is how a turn ended, after its final write.
type Final struct {
	State       store.TurnState
	Status      store.MessageStatus
	Text        string
	Code        string
	Message     string
	OutcomeJSON string
	Tainted     bool
	// FinalWriteFailed means the turn's final write failed: the saved reply may be missing
	// or older than Text.
	FinalWriteFailed bool
	// WriteFailures counts the other history writes that failed: step records and
	// periodic saves of streamed text.
	WriteFailures int
	// ContextWindow is the context window the provider stated during the turn, or the
	// turn's own ContextWindow.
	ContextWindow int
	// Compaction is the conversation's compaction after the turn, for the next turn.
	Compaction CompactionState
	// ConvPrivate and ConvUntrusted report the sticky conversation policy flags after the turn.
	ConvPrivate   bool
	ConvUntrusted bool
}

// Engine runs turns. One Engine serves the whole app so that a loopback model gets one
// request at a time across conversations.
type Engine struct {
	store Store
	clock func() time.Time

	mu    sync.Mutex
	local map[string]chan struct{}

	prefixes prefixCache
}

// NewEngine returns an Engine over st. A nil clock means time.Now.
func NewEngine(st Store, clock func() time.Time) *Engine {
	if clock == nil {
		clock = time.Now
	}
	return &Engine{store: st, clock: clock, local: make(map[string]chan struct{})}
}

// AcquireLocal takes the one request slot of the loopback model server key, waiting while
// it is busy, for a model request made outside a turn. An empty key returns at once.
func (e *Engine) AcquireLocal(ctx context.Context, key string) (release func(), err error) {
	return e.acquire(ctx, key, func() {})
}

// acquire takes the one request slot of a loopback model. When the slot is busy it calls
// onWait once and waits until the slot frees or ctx ends. An ended ctx never gets a slot.
func (e *Engine) acquire(ctx context.Context, key string, onWait func()) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if key == "" {
		return func() {}, nil
	}
	e.mu.Lock()
	slot, ok := e.local[key]
	if !ok {
		slot = make(chan struct{}, 1)
		e.local[key] = slot
	}
	e.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { <-slot }) }
	select {
	case slot <- struct{}{}:
		return release, nil
	default:
	}
	onWait()
	select {
	case slot <- struct{}{}:
		// select picks at random when the slot frees as ctx ends; a cancelled turn never sends.
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type ending struct {
	state       store.TurnState
	status      store.MessageStatus
	text        string
	code        string
	message     string
	outcomeJSON string
}

type run struct {
	e         *Engine
	t         Turn
	ctx       context.Context
	endBudget context.CancelFunc

	steps []store.TurnStep
	flags Flags
	// modelSteps and toolCalls count what the budgets cover; callSeq numbers the calls.
	modelSteps, toolCalls, callSeq int
	// budgetStartMs is when the time budget started, or 0 before the first model call.
	budgetStartMs int64
	// kept is the screened text of the earlier steps that called tools, each non-empty.
	kept []string
	// drafts is the ordered list of active (undiscarded) drafts saved in this turn.
	drafts []draftEntry
	// repeats maps a call key to its last result; fails counts failed calls in a row by tool.
	repeats map[string]*repeat
	fails   map[string]int
	// schemas holds pre-compiled schemas for the turn's catalog so Validate does not
	// re-parse JSON and recompile regular expressions on every tool call.
	schemas map[string]*model.CompiledSchema
	// awaiting says an interactive call of the current step opened a question, which ends the
	// turn once the step's calls all have results.
	awaiting bool
	// emptyRetried says the model already gave one empty answer this turn and was asked again.
	emptyRetried bool
	// lastFail is the latest tool result's failure message, if it has one.
	lastFail string
	// rawTail is streamed text after the last whitespace, not yet screened; display is
	// the screened text of the current step, as shown. stepShown says the current step
	// sent text to the sink.
	rawTail       strings.Builder
	display       strings.Builder
	pending       strings.Builder
	stepShown     bool
	lastNoticeMs  int64
	lastPersistMs int64
	writeFailures int
	// window is the context window the provider stated; compact is the replay view's
	// compaction, compactNext asks for one more before the next request, nearCompacted says
	// the turn compacted near the window and no prompt has fallen below it since, and
	// contextRetried says a context-length refusal was already retried.
	window         int
	compact        compaction
	compactNext    bool
	nearCompacted  bool
	contextRetried bool
}

type draftEntry struct {
	id   string
	data json.RawMessage
	kept int
}

type repeat struct {
	result string
	same   int
}

// Run drives t through bounded model and tool steps until the model answers in words, an
// interactive call opens a question for the user, or a hard stop ends the turn. Every tool
// call gets a result, and the model reads it in the next step. Each step is recorded before
// execution and completed before any later step. Streamed text is screened before display
// and saved on a bounded context that survives a stop.
func (e *Engine) Run(ctx context.Context, t Turn) Final {
	now := e.clock().UnixMilli()
	flags := Flags{
		Diagnose:      t.Diagnose,
		PrivateRead:   t.Carry.PrivateRead,
		WebCall:       t.Carry.WebCall,
		ConvPrivate:   t.ConvPrivate || t.Carry.PrivateRead,
		ConvUntrusted: t.ConvUntrusted,
	}
	r := &run{e: e, t: t, ctx: ctx, lastNoticeMs: now, lastPersistMs: now, flags: flags,
		repeats: make(map[string]*repeat), fails: make(map[string]int), schemas: compileCatalogSchemas(t.Catalog),
		window: t.ContextWindow, compact: compactionFrom(t.Compaction)}
	defer func() {
		if r.endBudget != nil {
			r.endBudget()
		}
	}()
	return r.finish(r.drive())
}

func (r *run) drive() ending {
	if err := r.ctx.Err(); err != nil {
		return r.endOnContext(err)
	}
	system := r.t.SystemPrompt
	if system == "" {
		system = systemPrompt
	}
	for {
		last := r.budgetEnded()
		cur := Current{TurnSeq: r.t.TurnSeq, Events: r.t.Events, UserText: r.t.UserText, Environment: r.t.Environment, Steps: r.steps, ConversationContext: r.t.ConversationContext}
		if last {
			cur.Notice = budgetNotice
		}
		if r.compactNext {
			// Near the window the turn compacts once, and again only after a prompt fell back
			// below it, so requests keep extending one compacted prefix instead of changing
			// it on every step. A refusal gets the full compaction below.
			_ = r.compact.advance(r.steps, r.t.Prior, false)
			r.compactNext, r.nearCompacted = false, true
		}
		req := Project(system, r.t.Catalog, r.t.Prior, cur, r.projector(), r.t.ModelID, r.t.Stream)
		req.CacheKey = r.t.CacheKey
		r.modelSteps++
		out, err, end := r.modelStep(req, last)
		switch {
		case end != nil:
			return *end
		case out.Stopped || r.canceled():
			return r.stopped(out.Text)
		case errors.Is(err, model.ErrContextLength):
			var ctxErr *model.ContextLengthError
			if errors.As(err, &ctxErr) && ctxErr.Window > 0 {
				r.window = ctxErr.Window
				if r.t.OnContextWindow != nil {
					r.t.OnContextWindow(r.window)
				}
			}
			// One retry with everything compactable compacted. The refused step did no work,
			// so it does not count toward the step budget. A second refusal in a row, or a
			// refusal with nothing left to compact, ends the turn.
			if r.contextRetried || !r.compact.advance(r.steps, r.t.Prior, true) {
				return r.failed(CodeContextFull, contextFullMessage, "")
			}
			r.contextRetried = true
			r.modelSteps--
			continue
		case errors.Is(err, model.ErrMalformedOutput):
			return r.failed(CodeModelInvalid, "The model's answer did not match the expected format.", out.Text)
		case err != nil:
			code, msg := r.t.Classify(err)
			end := r.failed(code, msg, out.Text)
			if out.Interrupted {
				end.status = store.StatusInterrupted
			}
			return end
		}
		// A step the provider took ends a run of refusals.
		r.contextRetried = false
		if len(out.Calls) > 0 {
			if end := r.runCalls(out.Calls, last); end != nil {
				return *end
			}
			if r.awaiting {
				return ending{state: store.TurnAwaitingUser, status: store.StatusComplete}
			}
			if !last {
				continue
			}
		}
		if strings.TrimSpace(out.Text) == "" {
			switch {
			case r.flags.Drafted:
				return ending{state: store.TurnAnswered, status: store.StatusComplete}
			case last && r.lastFail != "":
				return r.failed(CodeBudget, r.lastFail, "")
			case last:
				return r.failed(CodeBudget, "The turn reached its limit before the model answered in words.", "")
			case !r.emptyRetried:
				// A small local model sometimes stops with no text after a tool result. An
				// empty step is not projected, so the same request goes once more.
				r.emptyRetried = true
				continue
			case r.lastFail != "":
				return r.failed(CodeModelInvalid, r.lastFail, "")
			default:
				return r.failed(CodeModelInvalid, "The model gave no answer in words.", "")
			}
		}
		status := store.StatusComplete
		if out.Finish == "length" || out.Finish == "max_output_tokens" {
			status = store.StatusInterrupted
		}
		return ending{state: store.TurnAnswered, status: status, text: out.Text}
	}
}

func (r *run) maxModelSteps() int {
	return budget(r.t.MaxModelSteps, DefaultMaxModelSteps, r.t.WebMaxModelSteps, r.flags.PageText)
}

func (r *run) maxToolCalls() int {
	return budget(r.t.MaxToolCalls, DefaultMaxToolCalls, r.t.WebMaxToolCalls, r.flags.PageText)
}

// budget is the plain budget (plainDefault when unset), or the web budget once page text
// entered the turn, whichever is larger.
func budget(plain, plainDefault, web int, pageText bool) int {
	if plain <= 0 {
		plain = plainDefault
	}
	if pageText {
		return max(plain, web)
	}
	return plain
}

func (r *run) timeUp() bool {
	return r.t.TurnTimeout > 0 && r.budgetStartMs != 0 && r.nowMs()-r.budgetStartMs >= r.t.TurnTimeout.Milliseconds()
}

// budgetEnded reports whether the next model step is the last one.
func (r *run) budgetEnded() bool {
	return r.modelSteps >= r.maxModelSteps() || r.toolCalls >= r.maxToolCalls() || r.timeUp()
}

// modelStep sends one step. The calls of a step get their IDs here. The text of a step
// with calls is screened and kept, unless the step is the last one, whose text is the answer.
func (r *run) modelStep(req model.Request, last bool) (model.Outcome, error, *ending) {
	release, err := r.e.acquire(r.ctx, r.t.LocalModel, func() { r.notifyStep(NoticeWaiting, "Waiting for the local model") })
	if err != nil {
		end := r.endOnContext(err)
		return model.Outcome{}, nil, &end
	}
	defer release()
	r.startBudget()
	if err := r.ctx.Err(); err != nil {
		end := r.endOnContext(err)
		return model.Outcome{}, nil, &end
	}
	r.notifyStep(NoticeModel, "Asking the model")

	n := len(r.steps) + 1
	step := store.TurnStep{N: n, Kind: store.StepModel, StartedMs: r.nowMs()}
	if err := r.write(func(ctx context.Context) error { return r.e.store.AppendStep(ctx, r.t.ID, step) }); err != nil {
		end := r.failed(CodeHistoryWrite, "The turn could not be recorded, so the model was not asked.", "")
		return model.Outcome{}, nil, &end
	}
	r.display.Reset()
	r.rawTail.Reset()
	r.stepShown = false
	callCtx, cancelCall := r.ctx, context.CancelFunc(func() {})
	if r.t.CallTimeout > 0 {
		callCtx, cancelCall = context.WithTimeout(r.ctx, r.t.CallTimeout)
	}
	var out model.Outcome
	stepErr := callCtx.Err()
	if stepErr == nil {
		out, stepErr = r.t.Step(callCtx, req, r.onText)
	}
	if errors.Is(callCtx.Err(), context.DeadlineExceeded) && (stepErr == nil || out.Stopped) {
		out.Stopped = false
		stepErr = context.DeadlineExceeded
	}
	cancelCall()
	release()
	r.flushTail()

	step.EndedMs = r.nowMs()
	step.PromptTokens, step.OutputTokens = out.Usage.PromptTokens, out.Usage.OutputTokens
	observePromptTokens(r.window, out.Usage.PromptTokens, &r.nearCompacted, &r.compactNext)
	step.Diag = r.modelDiagnostics(req, last, out)
	var ctxErr *model.ContextLengthError
	if errors.As(stepErr, &ctxErr) && ctxErr.Window > 0 && step.Diag != nil {
		w := ctxErr.Window
		step.Diag.ContextWindow = &w
	}
	var end *ending
	switch {
	case out.Stopped || r.canceled():
		step.Outcome = outcomeStopped
	case errors.Is(stepErr, model.ErrMalformedOutput):
		step.Outcome, step.Code = outcomeMalformed, CodeModelInvalid
	case stepErr != nil:
		step.Outcome = outcomeError
		step.Code, _ = r.t.Classify(stepErr)
	case len(out.Calls) > 0:
		step.Outcome = outcomeCall
		for i := range out.Calls {
			r.callSeq++
			out.Calls[i].ID = fmt.Sprintf("call_%d", r.callSeq)
			step.Calls = append(step.Calls, store.StepCall{ID: out.Calls[i].ID, Name: out.Calls[i].Name, Args: out.Calls[i].Args})
		}
		if !last && strings.TrimSpace(out.Text) != "" {
			screened, err := r.screen(out.Text)
			if err != nil {
				step.Outcome, step.Code = outcomeError, CodeReplyScreen
				e := r.failed(CodeReplyScreen, "The reply could not be checked for private values, so it was not kept.", "")
				end = &e
			} else {
				step.Text = strings.TrimSpace(screened)
			}
		}
	case strings.TrimSpace(out.Text) == "":
		step.Outcome, step.Code = outcomeEmpty, CodeModelInvalid
	default:
		step.Outcome = outcomeReply
	}
	if writeEnd := r.finishStep(step); writeEnd != nil {
		return model.Outcome{}, nil, writeEnd
	}
	if end != nil {
		return model.Outcome{}, nil, end
	}
	if step.Text != "" {
		r.keep(step.Text)
	}
	return out, stepErr, nil
}

// runCalls answers the calls of one step in order. Every call gets a result and a step
// record. A call of the last step does not run. Calls past MaxCallsPerStep, in model order,
// do not run either; they count toward no budget and take no effect or interactive slot.
// When a step includes an interactive tool (such as ask_user), in or past the cap,
// non-interactive calls run first, effectful calls are skipped, and at most one interactive
// call within the cap runs last.
func (r *run) runCalls(calls []model.Call, last bool) *ending {
	isInteractive := func(call model.Call) bool {
		tool, known := r.t.Catalog.Lookup(call.Name)
		return known && tool.Spec().Interactive
	}
	hasInteractive := slices.ContainsFunc(calls, isInteractive)
	var extra []model.Call
	if n := r.t.MaxCallsPerStep; n > 0 && len(calls) > n {
		calls, extra = calls[:n:n], calls[n:]
	}
	var nonInteractive, interactive []model.Call
	for _, call := range calls {
		if isInteractive(call) {
			interactive = append(interactive, call)
			continue
		}
		nonInteractive = append(nonInteractive, call)
	}
	effect := false
	interactiveRan := false
	answerAll := func(calls []model.Call, overCap bool) *ending {
		for _, call := range calls {
			if end := r.callStep(call, last, overCap, &effect, hasInteractive, &interactiveRan); end != nil {
				return end
			}
		}
		return nil
	}
	if end := answerAll(nonInteractive, false); end != nil {
		return end
	}
	if end := answerAll(extra, true); end != nil {
		return end
	}
	return answerAll(interactive, false)
}

func (r *run) callStep(call model.Call, last, overCap bool, effect *bool, hasInteractive bool, interactiveRan *bool) *ending {
	if err := r.ctx.Err(); err != nil {
		end := r.endOnContext(err)
		return &end
	}
	tool, known := r.t.Catalog.Lookup(call.Name)
	if known {
		r.notifyStep(NoticeTool, "Running "+tool.Name())
	}
	step := store.TurnStep{N: len(r.steps) + 1, Kind: store.StepTool, Tool: call.Name, CallID: call.ID, ArgsJSON: string(call.Args), StartedMs: r.nowMs()}
	if err := r.write(func(ctx context.Context) error { return r.e.store.AppendStep(ctx, r.t.ID, step) }); err != nil {
		end := r.failed(CodeHistoryWrite, "The turn could not be recorded, so the tool did not run.", "")
		return &end
	}
	trace := r.newTrace(tool, known, call, last, overCap, *effect, hasInteractive, *interactiveRan)
	res, ran, pageText, publicRead, err := r.answer(tool, known, call, last, overCap, effect, hasInteractive, interactiveRan, &trace)
	if !ran {
		trace.Rule = traceCode(res.Code)
	} else if publicRead {
		trace.PublicRead = true
	}
	step.EndedMs = r.nowMs()
	var end *ending
	switch {
	case r.ctx.Err() != nil:
		e := r.endOnContext(r.ctx.Err())
		step.Outcome, step.Code = outcomeError, e.code
		if e.state == store.TurnStopped {
			step.Outcome = outcomeStopped
		}
		end = &e
	case errors.Is(err, ErrPrivacyScreen):
		step.Outcome, step.Code = outcomeError, CodeReplyScreen
		e := r.failed(CodeReplyScreen, "A tool result could not be checked for private values, so the turn ended.", "")
		end = &e
	case err != nil:
		step.Outcome, step.Code = outcomeError, CodeToolFailed
		e := r.failed(CodeToolFailed, "A tool failed unexpectedly, so the turn ended.", "")
		end = &e
	default:
		if res.Status == "" || len(res.Data) > 0 && !json.Valid(res.Data) {
			res = Fail(CodeInternal, RetryNever, "The tool failed.")
		}
		result, mErr := json.Marshal(res)
		if mErr != nil {
			res = Fail(CodeInternal, RetryNever, "The tool failed.")
			result, _ = json.Marshal(res)
		}
		step.Outcome, step.Code, step.ResultJSON = string(res.Status), res.Code, string(result)
		// Only an interactive call that ran and opened its question pauses the turn. The
		// answer, a decline or a later turn writes the call's one stored result.
		if ran && res.Status == StatusOK && tool.Spec().Interactive {
			step.Outcome, step.ResultJSON = outcomeAwaiting, ""
			r.awaiting = true
		}
	}
	flagsAfter := r.flags
	if end == nil {
		if ran {
			flagsAfter = observedFlags(r.flags, tool.Spec(), res, pageText, publicRead)
		} else if res.DisableDrafts {
			flagsAfter.DraftsOff = true
		}
	}
	trace.FlagsAfter = flagsTrace(flagsAfter)
	step.Diag = trace.diagnostics()
	if writeEnd := r.finishStep(step); writeEnd != nil {
		return writeEnd
	}
	if end != nil {
		return end
	}
	r.record(call, res, step.ResultJSON)
	if ran {
		r.observe(tool.Spec(), res, pageText, publicRead)
	} else if res.DisableDrafts {
		r.flags.DraftsOff = true
	}
	if err := r.ctx.Err(); err != nil {
		end := r.endOnContext(err)
		return &end
	}
	return nil
}

// answer is the result of one call: the engine's checks and the policy in order, then the
// tool. ran says the tool ran. pageText says it marked page text. publicRead says a tool
// with ReadsPrivate only read public data on this call. overCap marks a call past
// the step's call cap. trace records the gate that decided and what the policy read.
// Budget and step-effect slots are consumed only after a call passes pre-checks and policy.
func (r *run) answer(tool Tool, known bool, call model.Call, last, overCap bool, effect *bool, hasInteractive bool, interactiveRan *bool, trace *PolicyTrace) (res Result, ran, pageText, publicRead bool, err error) {
	trace.Gate = GateGuard
	if last || r.toolCalls >= r.maxToolCalls() || r.timeUp() {
		return notRun(CodeBudgetEnded, "The turn's budget ended, so this call did not run."), false, false, false, nil
	}
	if overCap {
		return notRun(CodeTooManyCalls, "This step had more calls than run in one step, so this call did not run. Make it in a later step."), false, false, false, nil
	}
	if !known {
		return Fail(CodeUnknownTool, RetryNever, "No tool has that name. Call a tool from the list."), false, false, false, nil
	}
	spec := tool.Spec()
	if spec.Effect != EffectNone {
		if hasInteractive {
			return notRun(CodeEffectWithInteractive, "An action with an effect cannot run in the same step as a question for the user."), false, false, false, nil
		}
		if *effect {
			return notRun(CodeOneEffect, "One call with an effect runs in a step. Make this call in a later step."), false, false, false, nil
		}
	}
	if spec.Interactive && *interactiveRan {
		return notRun(CodeOneInteractive, "Only one question for the user can run in a step."), false, false, false, nil
	}
	if r.fails[call.Name] >= failLimit {
		return notRun(CodeToolPaused, "This tool failed or was refused several times in a row, so it is paused for the rest of the turn."), false, false, false, nil
	}
	if rep := r.repeats[callKey(call)]; rep != nil && rep.same >= repeatLimit {
		return notRun(CodeRepeatedCall, "This call already ran with the same arguments and gave the same result each time. Use that result."), false, false, false, nil
	}
	trace.Gate = GateSchema
	if compiled := r.schemas[call.Name]; compiled != nil {
		if err := compiled.Validate(call.Args); err != nil {
			return InvalidArguments(err), false, false, false, nil
		}
	} else if err := model.ValidateArgs(tool.Params(), call.Args); err != nil {
		return InvalidArguments(err), false, false, false, nil
	}
	r.toolCalls++
	var fields []Field
	if fe, ok := tool.(FieldExtractor); ok {
		extracted, fErr := fe.ExtractFields(r.ctx, call.Args)
		if fErr != nil {
			var recPtr *RecoverableError
			var rec RecoverableError
			switch {
			case errors.As(fErr, &recPtr) && recPtr != nil:
				trace.Gate = GateTool
				return recPtr.Result(), false, false, false, nil
			case errors.As(fErr, &rec):
				trace.Gate = GateTool
				return rec.Result(), false, false, false, nil
			default:
				return Result{}, false, false, false, fErr
			}
		}
		fields = extracted
	}
	trace.Gate = GatePolicy
	d := Decide(spec, fields, r.flags, r.t.Kind, r.t.ExplainOnly)
	trace.Policy = policyInput(tool.Params(), fields, r.flags, r.t.Kind, r.t.ExplainOnly, d)
	// The engine has no dialog of its own. An Ask runs only a tool that confirms its exact
	// change with the user (Spec.Confirms), which then opens its dialog with the warning of
	// UntrustedApproval; the engine refuses any other answer that is not Allow.
	if d.Answer == Ask && !spec.Confirms {
		d = Decision{Answer: Deny, Code: d.Code}
	}
	if d.Answer != Allow && d.Answer != Ask {
		res := Denied(d.Code, denyMessages[d.Code])
		if len(d.Conflict) > 0 || len(d.ConflictIndices) > 0 {
			payload := make(map[string]any, 2)
			if len(d.Conflict) > 0 {
				payload["conflict"] = d.Conflict
			}
			if len(d.ConflictIndices) > 0 {
				payload["conflict_indices"] = d.ConflictIndices
			}
			res.Data, _ = json.Marshal(payload)
		}
		return res, false, false, false, nil
	}
	if spec.Effect != EffectNone {
		*effect = true
	}
	if spec.Interactive {
		*interactiveRan = true
	}
	trace.Gate, trace.Ran = GateTool, true
	state := &toolContext{validated: true, carry: Carry{PrivateRead: r.flags.PrivateRead, WebCall: r.flags.WebCall}}
	if d.Answer == Ask {
		state.askCode = d.Code
	}
	res, err = tool.Exec(context.WithValue(r.ctx, toolContextKey{}, state), call)
	untrusted := spec.Ingests && state.pageText.Load() || state.untrusted.Load()
	return res, true, untrusted, spec.Reads == ReadsPrivate && state.publicRead.Load(), err
}

func compileCatalogSchemas(cat Catalog) map[string]*model.CompiledSchema {
	if len(cat) == 0 {
		return nil
	}
	out := make(map[string]*model.CompiledSchema, len(cat))
	seen := make(map[string]bool, len(cat))
	for _, t := range cat {
		name := t.Name()
		if seen[name] {
			continue
		}
		seen[name] = true
		if c, err := model.CompileSchema(t.Params()); err == nil {
			out[name] = c
		}
	}
	return out
}

var repeatAmtHandleRe = regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`)

// normalizeRepeatResult folds monotonic [AMT_N] handles so repeated identical private reads
// that mint fresh amount handles still trigger the repeat guard (Eval #5).
func normalizeRepeatResult(result string) string {
	if !strings.Contains(result, "[AMT_") {
		return result
	}
	return repeatAmtHandleRe.ReplaceAllString(result, "[AMT]")
}

// record keeps what the loop guard needs: the result of each call key, and the failed
// calls in a row of each tool.
func (r *run) record(call model.Call, res Result, result string) {
	if res.Status == StatusNotRun {
		return
	}
	key := callKey(call)
	normResult := normalizeRepeatResult(result)
	if rep := r.repeats[key]; rep != nil && rep.result == normResult {
		rep.same++
	} else {
		r.repeats[key] = &repeat{result: normResult, same: 1}
	}
	switch res.Status {
	// A refused dialog counts, so a tool cannot keep opening dialogs that the user refuses.
	case StatusError, StatusDenied, StatusDeclined:
		r.fails[call.Name]++
		r.lastFail = res.Message
	case StatusOK:
		r.fails[call.Name] = 0
		r.lastFail = ""
	}
}

// observe sets the flags of the turn after a tool ran.
func (r *run) observe(spec Spec, res Result, pageText, publicRead bool) {
	r.flags = observedFlags(r.flags, spec, res, pageText, publicRead)
	if res.DraftSaved && res.Status == StatusOK {
		r.drafts = append(r.drafts, draftEntry{id: res.DraftID, data: res.Data, kept: len(r.kept)})
	}
	if res.DraftDiscarded && res.Status == StatusOK && len(r.drafts) > 0 {
		removed := false
		if res.DraftID != "" {
			for i := len(r.drafts) - 1; i >= 0; i-- {
				if r.drafts[i].id == res.DraftID {
					r.drafts = append(r.drafts[:i], r.drafts[i+1:]...)
					removed = true
					break
				}
			}
		}
		if !removed {
			r.drafts = r.drafts[:len(r.drafts)-1]
		}
	}
}

// observedFlags is f after a tool with spec ran and returned res.
func observedFlags(f Flags, spec Spec, res Result, pageText, publicRead bool) Flags {
	if spec.Ingests {
		f.WebCall = true
	}
	// pageText says untrusted data entered the result: page text of a tool that ingests, or
	// data any tool marked with MarkUntrustedData.
	if pageText {
		f.PageText = true
		f.ConvUntrusted = true
	}
	if spec.Reads == ReadsPrivate && !publicRead {
		f.PrivateRead = true
		f.ConvPrivate = true
	}
	if res.DisableDrafts {
		f.DraftsOff = true
	}
	if res.DraftSaved && res.Status == StatusOK {
		f.ActiveDrafts++
		f.Drafted = true
	}
	if res.DraftDiscarded && res.Status == StatusOK {
		if f.ActiveDrafts > 0 {
			f.ActiveDrafts--
		}
		f.Drafted = f.ActiveDrafts > 0
	}
	return f
}

// newTrace starts the trace of one call with the loop state that its guards read.
func (r *run) newTrace(tool Tool, known bool, call model.Call, last, overCap, effect, hasInteractive, interactiveRan bool) PolicyTrace {
	t := PolicyTrace{V: policyTraceVersion, Known: known, Counters: Counters{
		ModelSteps: r.modelSteps, ToolCalls: r.toolCalls, FailStreak: r.fails[call.Name],
		EffectLatched: effect, HasInteractive: hasInteractive, InteractiveRan: interactiveRan, OverCap: overCap, LastStep: last,
	}}
	if rep := r.repeats[callKey(call)]; rep != nil {
		t.Counters.RepeatCount = rep.same
	}
	if known {
		t.Spec = specTrace(tool.Spec())
	}
	return t
}

// modelDiagnostics is the step_diagnostics row of a model step: what the adapter measured,
// the finish class, and the size, digest and prefix of the request the step sent.
func (r *run) modelDiagnostics(req model.Request, last bool, out model.Outcome) *store.StepDiagnostics {
	d := &store.StepDiagnostics{
		TTFTMs:          out.Diag.FirstByteMs,
		RetryCount:      out.Diag.Retries,
		FinishReason:    model.FinishClass(out.Finish),
		CacheReadTokens: out.Diag.CachedTokens,
		BudgetNotice:    &last,
	}
	shape, err := ShapeRequest(req)
	if err != nil {
		return d
	}
	d.RequestBytes, d.RequestDigest = &shape.Bytes, shape.Digest
	if prev, ok := r.e.prefixes.swap(r.t.ConversationID, shape); ok {
		reused, breakIndex, extends := shape.Prefix(prev)
		d.PrefixReusedBytes = &reused
		if !extends {
			d.PrefixBreakIndex = &breakIndex
		}
	}
	return d
}

// callKey names a call by its tool and its arguments in one fixed order.
func callKey(call model.Call) string {
	args := string(call.Args)
	dec := json.NewDecoder(bytes.NewReader(call.Args))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) == nil {
		if canonical, err := json.Marshal(v); err == nil {
			args = string(canonical)
		}
	}
	return call.Name + "\x00" + args
}

// startBudget starts the time budget at the first model call. The context ends a grace
// period after the budget, so the last step can still run.
func (r *run) startBudget() {
	if r.endBudget != nil || r.t.TurnTimeout <= 0 {
		return
	}
	grace := lastStepGrace
	if r.t.CallTimeout > 0 {
		grace = r.t.CallTimeout
	}
	r.budgetStartMs = r.nowMs()
	r.ctx, r.endBudget = context.WithTimeout(r.ctx, r.t.TurnTimeout+grace)
}

func (r *run) finishStep(step store.TurnStep) *ending {
	if err := r.write(func(ctx context.Context) error { return r.e.store.FinishStep(ctx, r.t.ID, step) }); err != nil {
		end := r.failed(CodeHistoryWrite, "The turn ended because its step could not be saved.", "")
		return &end
	}
	r.steps = append(r.steps, step)
	return nil
}

// finish screens the text of the last step, joins it to the kept text of the earlier steps,
// and writes the turn. A turn that saved a draft ends proposed however it ended, so its
// draft reaches review; with no text after the draft it keeps the app's proposal note.
func (r *run) finish(end ending) Final {
	r.flushDelta()
	text := end.text
	if text != "" {
		screened, err := r.screen(text)
		if err != nil {
			// A draft is already saved for review; the turn keeps its state without the text.
			if !r.flags.Drafted {
				end = r.failed(CodeReplyScreen, "The reply could not be checked for private values, so it was not kept.", "")
			}
			screened = ""
		}
		text = screened
	}
	shown := r.stepShown
	if r.flags.Drafted && len(r.drafts) > 0 {
		lastDraft := r.drafts[len(r.drafts)-1]
		end.state, end.outcomeJSON = store.TurnProposed, string(lastDraft.data)
		if strings.TrimSpace(text) == "" && len(r.kept) == lastDraft.kept && r.t.ProposalText != nil {
			// A note the screen cannot check is not kept.
			if note, err := r.screen(r.t.ProposalText()); err == nil {
				text, shown = note, false
			}
		}
	}
	if end.status == store.StatusComplete && strings.TrimSpace(text) != "" && !shown {
		r.emit(text)
	}
	full := r.joined(text)
	fin := store.TurnFinish{
		TurnID:      r.t.ID,
		Text:        full,
		Status:      end.status,
		State:       end.state,
		Tainted:     r.flags.PageText,
		OutcomeJSON: end.outcomeJSON,
		OutcomeCode: end.code,
		NowMs:       r.nowMs(),
	}
	fctx, cancel := r.writeContext()
	finalErr := r.e.store.FinishTurn(fctx, fin)
	cancel()
	if finalErr != nil && end.state == store.TurnProposed {
		end = r.failed(CodeHistoryWrite, "The payment proposal could not be saved.", "")
	}
	return Final{
		State:            end.state,
		Status:           end.status,
		Text:             full,
		Code:             end.code,
		Message:          end.message,
		OutcomeJSON:      end.outcomeJSON,
		Tainted:          r.flags.PageText,
		FinalWriteFailed: finalErr != nil,
		WriteFailures:    r.writeFailures,
		ContextWindow:    r.window,
		Compaction:       r.compact.state(),
		ConvPrivate:      r.flags.ConvPrivate || r.flags.PrivateRead,
		ConvUntrusted:    r.flags.ConvUntrusted || r.flags.PageText,
	}
}

// projector is the turn's ContextProjector after the engine's compaction view, which runs
// first so a projector the app sets sees the compacted history.
func (r *run) projector() ContextProjector {
	if r.compact.count == 0 {
		return r.t.ContextProjector
	}
	c, next := r.compact, r.t.ContextProjector
	return func(prior []Prior, cur Current) ([]Prior, Current) {
		prior, cur = c.apply(prior, cur)
		if next != nil {
			return next(prior, cur)
		}
		return prior, cur
	}
}

func (r *run) screen(text string) (string, error) {
	if text == "" {
		return "", nil
	}
	sctx, cancel := r.writeContext()
	defer cancel()
	return r.t.ScreenReply(sctx, text)
}

// keep adds the screened text of a step that called tools to the turn's text, and shows it
// if the stream did not.
func (r *run) keep(text string) {
	if !r.stepShown {
		r.emit(text)
	}
	r.kept = append(r.kept, text)
}

// joined is the turn's text: the kept text of the earlier steps, then current if not empty.
func (r *run) joined(current string) string {
	parts := r.kept
	if strings.TrimSpace(current) != "" {
		parts = append(parts[:len(parts):len(parts)], current)
	}
	return strings.Join(parts, stepSeparator)
}

// emit sends screened text of the current step that the stream did not show.
func (r *run) emit(text string) {
	if !r.stepShown && len(r.kept) > 0 {
		r.pending.WriteString(stepSeparator)
	}
	r.stepShown = true
	r.pending.WriteString(text)
	r.flushDelta()
}

func (r *run) stopped(text string) ending {
	return ending{state: store.TurnStopped, status: store.StatusStopped, text: text}
}

func (r *run) failed(code, message, text string) ending {
	return ending{state: store.TurnFailed, status: store.StatusError, text: text, code: code, message: message}
}

func (r *run) endOnContext(err error) ending {
	if errors.Is(err, context.Canceled) {
		return r.stopped("")
	}
	code, msg := r.t.Classify(err)
	return r.failed(code, msg, "")
}

func (r *run) canceled() bool {
	return errors.Is(r.ctx.Err(), context.Canceled)
}

// writeContext is a bounded context for a write that a stop does not cancel.
func (r *run) writeContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.ctx), writeTimeout)
}

// write runs one step or periodic history write and counts a failure.
func (r *run) write(fn func(context.Context) error) error {
	ctx, cancel := r.writeContext()
	defer cancel()
	err := fn(ctx)
	if err != nil {
		r.writeFailures++
	}
	return err
}

// onText receives stream text that already went through the adapter's stream redactor,
// which removes secrets. It holds back the text after the last whitespace and shows the
// rest: an address, URL or hash holds no whitespace, so a completed segment never splits
// one. The held tail grows until whitespace or the end of the step.
func (r *run) onText(s string) {
	if s == "" {
		return
	}
	r.rawTail.WriteString(s)
	raw := r.rawTail.String()
	i := strings.LastIndexFunc(raw, unicode.IsSpace)
	if i < 0 {
		return
	}
	_, size := utf8.DecodeRuneInString(raw[i:])
	r.rawTail.Reset()
	r.rawTail.WriteString(raw[i+size:])
	r.show(raw[:i+size])
}

func (r *run) flushTail() {
	if r.rawTail.Len() == 0 {
		return
	}
	tail := r.rawTail.String()
	r.rawTail.Reset()
	r.show(tail)
}

// show screens one completed segment of streamed text, then sends and saves the screened
// text. A segment the screen cannot check is withheld; the final text replaces the stream.
func (r *run) show(segment string) {
	sctx, cancel := r.writeContext()
	screened, err := r.t.ScreenReply(sctx, segment)
	cancel()
	if err != nil || screened == "" {
		return
	}
	if !r.stepShown && len(r.kept) > 0 {
		r.pending.WriteString(stepSeparator)
	}
	r.stepShown = true
	r.display.WriteString(screened)
	r.pending.WriteString(screened)
	now := r.nowMs()
	if r.pending.Len() >= noticeMaxBatch || now-r.lastNoticeMs >= noticeCoalesceMs {
		r.flushDelta()
	}
	if now-r.lastPersistMs >= persistIntervalMs {
		r.lastPersistMs = now
		text := r.joined(r.display.String())
		_ = r.write(func(ctx context.Context) error {
			return r.e.store.UpdateMessage(ctx, r.t.AssistantMessageID, text, store.StatusStreaming, now)
		})
	}
}

func (r *run) flushDelta() {
	if r.pending.Len() == 0 {
		return
	}
	batch := r.pending.String()
	r.pending.Reset()
	r.lastNoticeMs = r.nowMs()
	if r.t.Sink != nil {
		r.t.Sink.Delta(batch)
	}
}

func (r *run) notifyStep(kind, label string) {
	r.flushDelta()
	if r.t.Sink != nil {
		r.t.Sink.Step(kind, label)
	}
}

func (r *run) nowMs() int64 { return r.e.clock().UnixMilli() }
