package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// legacyLocalCardTurn is the config hash of card replies that an earlier build stored as
// local turns without a model call.
const legacyLocalCardTurn = "local-card-v1"

const (
	maxChatMessageBytes    = 64 * 1024
	maxConversationNameLen = 120
)

type activeTurn struct {
	turnID string
	cancel context.CancelFunc
	done   chan struct{}
	// event marks a follow-up turn, which a user turn stops (spec 11.5). preempted says a user
	// turn or a delete of the conversation stopped it, so its end starts no further follow-up.
	event     bool
	preempted atomic.Bool
}

type resolvedBaseCacheEntry struct {
	baseURL string
	err     error
}

// ListConversations returns all saved conversations with pinned destination and read-only status.
func (a *API) ListConversations(ctx context.Context, _ ListConversationsRequest) (ListConversationsResponse, error) {
	if err := a.requireStore(); err != nil {
		return ListConversationsResponse{}, err
	}
	convs, err := a.store.ListConversations(ctx)
	if err != nil {
		return ListConversationsResponse{}, err
	}
	st, err := a.store.GetSettings(ctx)
	if err != nil {
		return ListConversationsResponse{}, err
	}
	models, err := a.store.ListModelConnections(ctx)
	if err != nil {
		return ListConversationsResponse{}, err
	}
	byID := make(map[string]store.ModelConnection, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}

	// Deduplicate Keychain lookups across conversations and short-circuit on lock/denial.
	cache := make(map[string]resolvedBaseCacheEntry)
	var keychainShortCircuitErr error
	resolveBase := func(mc store.ModelConnection) (string, error) {
		if !mc.URLInKeychain && mc.AuthKind == store.AuthNone {
			return mc.BaseURL, nil
		}
		if entry, ok := cache[mc.ID]; ok {
			return entry.baseURL, entry.err
		}
		if keychainShortCircuitErr != nil {
			return "", keychainShortCircuitErr
		}
		baseURL, rErr := a.resolveConnectionBaseURL(ctx, mc)
		cache[mc.ID] = resolvedBaseCacheEntry{baseURL: baseURL, err: rErr}
		if rErr != nil {
			var apiErr *APIError
			if errors.As(rErr, &apiErr) && (apiErr.Code == "keychain_locked" || apiErr.Code == "keychain_denied" || apiErr.Code == "keychain_unavailable") {
				keychainShortCircuitErr = rErr
			}
		}
		return baseURL, rErr
	}

	out := make([]ConversationView, 0, len(convs))
	for _, c := range convs {
		out = append(out, a.buildConversationView(c, st.DefaultModelID, byID, resolveBase))
	}
	return ListConversationsResponse{Conversations: out}, nil
}

// CreateConversation creates a new unbound conversation that will pin to the current default model on first send.
func (a *API) CreateConversation(ctx context.Context, req CreateConversationRequest) (CreateConversationResponse, error) {
	if err := a.requireStore(); err != nil {
		return CreateConversationResponse{}, err
	}
	name := sanitizeSingleLineText(req.Name, maxConversationNameLen)
	if name == "" {
		name = "New Conversation"
	}

	id, err := newOpaqueID("conv_")
	if err != nil {
		return CreateConversationResponse{}, err
	}
	nowMs := a.clock().UnixMilli()
	c := store.Conversation{
		ID:          id,
		Name:        name,
		CreatedAtMs: nowMs,
		UpdatedAtMs: nowMs,
	}
	if err := a.store.CreateConversation(ctx, c); err != nil {
		return CreateConversationResponse{}, err
	}
	view, err := a.loadConversationView(ctx, c)
	if err != nil {
		return CreateConversationResponse{}, err
	}
	return CreateConversationResponse{Conversation: view}, nil
}

// GetConversation loads a conversation's metadata, read-only status, and contiguous messages.
func (a *API) GetConversation(ctx context.Context, req GetConversationRequest) (GetConversationResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetConversationResponse{}, err
	}
	convID := strings.TrimSpace(req.ConversationID)
	c, err := a.store.GetConversation(ctx, convID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return GetConversationResponse{}, NewError("not_found", "conversation not found")
		}
		return GetConversationResponse{}, err
	}
	msgs, err := a.store.ListMessages(ctx, convID)
	if err != nil {
		if errors.Is(err, store.ErrSequenceGap) {
			return GetConversationResponse{}, NewError("corrupt_history", "conversation history sequence integrity check failed")
		}
		return GetConversationResponse{}, err
	}
	view, err := a.loadConversationView(ctx, c)
	if err != nil {
		return GetConversationResponse{}, err
	}

	msgViews := make([]MessageView, 0, len(msgs))
	for _, m := range msgs {
		msgViews = append(msgViews, toMessageView(m))
	}
	msgViews = a.revealMessages(ctx, convID, msgs, msgViews)
	// A reply whose turn used the private wallet shows its live sync and operation state.
	if touched, err := a.store.TurnsWithTools(ctx, convID, privateBalanceTool, privateSendTool, privateSetupTool); err != nil {
		logCause("chat-private-wallet", err)
	} else {
		for i := range msgViews {
			msgViews[i].PrivateWallet = msgViews[i].Role == string(store.RoleAssistant) && touched[msgViews[i].TurnID]
		}
	}
	questions, err := a.questionViews(ctx, convID)
	if err != nil {
		return GetConversationResponse{}, err
	}
	events, err := a.eventViews(ctx, convID)
	if err != nil {
		return GetConversationResponse{}, err
	}
	return GetConversationResponse{
		Conversation: view,
		Messages:     msgViews,
		Questions:    questions,
		Events:       events,
	}, nil
}

// RenameConversation updates a conversation's title.
func (a *API) RenameConversation(ctx context.Context, req RenameConversationRequest) (RenameConversationResponse, error) {
	if err := a.requireStore(); err != nil {
		return RenameConversationResponse{}, err
	}
	convID := strings.TrimSpace(req.ConversationID)
	name := sanitizeSingleLineText(req.Name, maxConversationNameLen)
	if convID == "" || name == "" {
		return RenameConversationResponse{}, NewError("invalid_params", "valid conversationId and non-empty name (<= 120 bytes) are required")
	}
	if err := a.store.RenameConversation(ctx, convID, name, a.clock().UnixMilli()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return RenameConversationResponse{}, NewError("not_found", "conversation not found")
		}
		return RenameConversationResponse{}, err
	}
	c, err := a.store.GetConversation(ctx, convID)
	if err != nil {
		return RenameConversationResponse{}, err
	}
	view, err := a.loadConversationView(ctx, c)
	if err != nil {
		return RenameConversationResponse{}, err
	}
	return RenameConversationResponse{Conversation: view}, nil
}

// SetExplainOnly stores the user's Explain only switch of a conversation. A turn reads it
// when it starts, so a change during a turn applies from the next turn. No tool reads or
// writes it.
func (a *API) SetExplainOnly(ctx context.Context, req SetExplainOnlyRequest) (SetExplainOnlyResponse, error) {
	if err := a.requireStore(); err != nil {
		return SetExplainOnlyResponse{}, err
	}
	convID := strings.TrimSpace(req.ConversationID)
	if convID == "" {
		return SetExplainOnlyResponse{}, NewError("invalid_params", "conversationId is required")
	}
	if err := a.store.SetConversationExplainOnly(ctx, convID, req.On); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return SetExplainOnlyResponse{}, NewError("not_found", "conversation not found")
		}
		return SetExplainOnlyResponse{}, err
	}
	c, err := a.store.GetConversation(ctx, convID)
	if err != nil {
		return SetExplainOnlyResponse{}, err
	}
	view, err := a.loadConversationView(ctx, c)
	if err != nil {
		return SetExplainOnlyResponse{}, err
	}
	return SetExplainOnlyResponse{Conversation: view}, nil
}

// DeleteConversation cancels any active generation for the conversation and deletes it.
func (a *API) DeleteConversation(ctx context.Context, req DeleteConversationRequest) (DeleteConversationResponse, error) {
	if err := a.requireStore(); err != nil {
		return DeleteConversationResponse{}, err
	}
	convID := strings.TrimSpace(req.ConversationID)
	if convID == "" {
		return DeleteConversationResponse{}, NewError("invalid_params", "conversationId is required")
	}

	// Cancel and await any in-flight generation and background compaction before deleting rows (VHA-011).
	a.stopAndWaitTurn(convID)
	a.stopAndWaitContextJob(convID)
	// Check active dispatches/call actions before removing attached document files on disk (H-SURV-13).
	if active, err := a.store.HasActiveExecution(ctx, convID); err != nil {
		return DeleteConversationResponse{}, err
	} else if active {
		return DeleteConversationResponse{}, NewError("active_execution", "Cannot delete a conversation while a payment or contract call from it is still in flight.")
	}
	// Cancel any in-flight document reads and delete transient/legacy document files on disk.
	a.cleanupConversationDocuments(ctx, convID)

	if err := a.store.DeleteConversation(ctx, convID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DeleteConversationResponse{}, NewError("not_found", "conversation not found")
		}
		if errors.Is(err, store.ErrActiveExecution) {
			return DeleteConversationResponse{}, NewError("active_execution", "Cannot delete a conversation while a payment or contract call from it is still in flight.")
		}
		return DeleteConversationResponse{}, err
	}
	return DeleteConversationResponse{Deleted: true}, nil
}

// SendChat validates input (including InputGuard), reserves the per-conversation turn slot
// before reading/pinning state (preventing DA-11 TOCTOU races), enforces requestId idempotency,
// screens the user text into handles, persists the user message, the streaming assistant
// message and the turns row, and hands the turn to the engine. While the conversation has an
// open question, the text answers it (spec 9): the turn is an answer turn that continues the
// question's request.
func (a *API) SendChat(ctx context.Context, req SendChatRequest) (SendChatResponse, error) {
	if err := a.requireStore(); err != nil {
		return SendChatResponse{}, err
	}
	convID := strings.TrimSpace(req.ConversationID)
	text := strings.TrimSpace(req.Text)
	reqID := strings.TrimSpace(req.RequestID)
	if convID == "" || (text == "" && len(req.DocumentIDs) == 0) {
		return SendChatResponse{}, NewError("invalid_params", "conversationId and non-empty text (or an attached document) are required")
	}
	if !utf8.ValidString(text) || len(text) > maxChatMessageBytes {
		return SendChatResponse{}, NewError("invalid_params", "message exceeds 64 KiB or contains invalid UTF-8")
	}
	if len(reqID) > 128 {
		return SendChatResponse{}, NewError("invalid_params", "requestId exceeds maximum length")
	}
	choices, err := labelChoices(req.Choices)
	if err != nil {
		return SendChatResponse{}, err
	}
	effort, err := parseReasoningEffort(req.ReasoningEffort)
	if err != nil {
		return SendChatResponse{}, err
	}
	if len(req.Pasted) > maxPastedStrings {
		// More pastes than Go reads only keep the rest as typed text; the message still sends.
		req.Pasted = req.Pasted[:maxPastedStrings]
	}
	for _, p := range req.Pasted {
		if !utf8.ValidString(p) || len(p) > maxChatMessageBytes {
			return SendChatResponse{}, NewError("invalid_params", "a pasted string exceeds 64 KiB or contains invalid UTF-8")
		}
	}
	return a.startTurn(ctx, turnInput{convID: convID, text: text, reqID: reqID, choices: req.Choices, labelChoices: choices, documentIDs: req.DocumentIDs, effort: effort, pasted: req.Pasted})
}

// AnswerQuestion answers the open question of a conversation with a click on its card, or
// closes it with "Cancel question", and starts the answer turn. Go reads the chosen option's
// token from the stored question, so the click names an option and never a value, and the
// option keeps its origin: a click is not typing. A question that is no longer open starts
// no turn and returns question_closed.
func (a *API) AnswerQuestion(ctx context.Context, req AnswerQuestionRequest) (AnswerQuestionResponse, error) {
	if err := a.requireStore(); err != nil {
		return AnswerQuestionResponse{}, err
	}
	convID := strings.TrimSpace(req.ConversationID)
	questionID := strings.TrimSpace(req.QuestionID)
	if convID == "" || questionID == "" || len(questionID) > 128 || req.Cancel == (req.ChoiceIndex != nil) {
		return AnswerQuestionResponse{}, NewError("invalid_params", "conversationId, questionId and either choiceIndex or cancel are required")
	}
	click := questionClick{questionID: questionID, cancel: req.Cancel}
	if req.ChoiceIndex != nil {
		click.choice = *req.ChoiceIndex
	}
	res, err := a.startTurn(ctx, turnInput{convID: convID, click: &click})
	if err != nil {
		return AnswerQuestionResponse{}, err
	}
	return AnswerQuestionResponse{
		ConversationID:   res.ConversationID,
		TurnID:           res.TurnID,
		UserMessage:      res.UserMessage,
		AssistantMessage: res.AssistantMessage,
	}, nil
}

// turnInput is what starts a turn: text that the user typed, a click on the card of the
// open question, or settlement events that a follow-up turn reports.
type turnInput struct {
	convID, text, reqID string
	choices             []LabelChoice
	labelChoices        map[string]string
	documentIDs         []string
	effort              model.Effort
	// pasted are the strings the user pasted into the composer (SendChatRequest.Pasted).
	pasted []string
	// click answers or closes the open question; nil for typed text.
	click *questionClick
	// followUp starts a follow-up turn; nil for a user turn.
	followUp *followUpInput
}

// followUpInput is a follow-up turn's start: eventID names the event the user asked to follow
// up, and is empty when pending follow-ups start the turn on their own.
type followUpInput struct {
	eventID string
}

// auto reports whether pending follow-ups started the turn on their own.
func (f *followUpInput) auto() bool { return f != nil && f.eventID == "" }

// questionClick is a click on a question's card: the chosen option, or Cancel question.
type questionClick struct {
	questionID string
	choice     int
	cancel     bool
}

// startTurn runs the turn setup of SendChat, AnswerQuestion and follow-up turns and hands the
// turn to the engine. Typed text goes through InputGuard and the user screen; a click has no
// text, and its answer is the option Go stored with the question; a follow-up turn has no
// text, and carries the events recorded since the turn before it.
func (a *API) startTurn(ctx context.Context, in turnInput) (_ SendChatResponse, sendErr error) {
	entered := a.clock()
	convID, text, reqID, choices := in.convID, in.text, in.reqID, in.labelChoices
	typed := in.click == nil && in.followUp == nil

	// Fast-path idempotency check before reserving a turn slot or running InputGuard.
	if typed && reqID != "" {
		if dupResp, ok, err := a.lookupDuplicateSend(ctx, convID, reqID); err != nil {
			return SendChatResponse{}, err
		} else if ok {
			return dupResp, nil
		}
	}

	// Run InputGuard BEFORE any persistence, logging, or model egress (DA-16). Addresses
	// are not blocked here: screenUserTurn replaces them with handles. Locally recorded
	// receipt hashes pass via InputGuard's zero-network KnownLocalTx lookup and become
	// [TX_N] handles in screenUserTurn; all unknown 64-hex values stay blocked here. A
	// blocked answer to an open question leaves the question open.
	if typed && a.inputGuard != nil {
		decision, gErr := a.inputGuard.CheckUserInput(ctx, text)
		if gErr != nil {
			return SendChatResponse{}, NewError("guard_error", "input guard failed")
		}
		if decision.Blocked && decision.Category != GuardCategoryAddress {
			msg := decision.Message
			if msg == "" {
				msg = "message blocked by privacy guard (" + decision.Category + ")"
			}
			return SendChatResponse{}, NewError("input_blocked", msg)
		}
	}

	// Reserve the per-conversation turn slot BEFORE loading conversation state, resolving
	// the pinned/default model, loading history, or binding destination (prevents DA-11 TOCTOU).
	turnID, err := newOpaqueID("turn_")
	if err != nil {
		return SendChatResponse{}, err
	}
	// Every request of the setup and of the turn is filed under the turn.
	ctx = core.WithScope(ctx, turnID)
	// The turn outlives this IPC call but not the app: it derives from the app lifetime.
	// The engine starts its deadline once the local model is available.
	turnCtx, cancel := context.WithCancel(a.lifetime)
	if corr := core.RefOf(ctx); corr != "" && corr.Validate() == nil {
		turnCtx = core.WithRef(turnCtx, corr)
	} else if freshCorr, cErr := core.NewCorrelationID(); cErr == nil {
		turnCtx = core.WithRef(turnCtx, freshCorr)
	}
	turnCtx = core.WithScope(turnCtx, turnID)
	active := &activeTurn{
		turnID: turnID,
		cancel: cancel,
		done:   make(chan struct{}),
		event:  in.followUp != nil,
	}
	if err := a.reserveTurn(ctx, convID, active, in.followUp == nil); err != nil {
		cancel()
		return SendChatResponse{}, err
	}

	freeSlot := func() {
		a.turnsMu.Lock()
		if cur, ok := a.activeTurns[convID]; ok && cur == active {
			delete(a.activeTurns, convID)
		}
		a.turnsMu.Unlock()
	}

	launched := false
	defer func() {
		if !launched {
			cancel()
			freeSlot()
			close(active.done)
			// Follow-ups that waited behind this start may run now, unless a stop preempted it.
			// A follow-up that fired on its own and could not start skipped them instead.
			if !in.followUp.auto() && !active.preempted.Load() {
				a.kickFollowUp(convID)
			}
		}
	}()
	if in.followUp.auto() {
		// A follow-up that cannot start when it fires is skipped; the user can still ask for it,
		// so an open chat reads its status lines again.
		defer func() {
			if sendErr != nil && !launched {
				if err := a.store.SkipPendingFollowUps(context.WithoutCancel(ctx), convID); err != nil {
					logCause("follow-up", err)
				} else if a.notifier != nil {
					a.notifier.Notify(Notice{Kind: "chat.follow_up_skipped", Payload: ChatFollowUpSkippedNotice{ConversationID: convID}})
				}
			}
		}()
	}

	// StopChat cancels turnCtx. Until the engine takes the turn, the setup
	// below (model and Keychain reads, screening, the detector and tool
	// planning) runs on ctx, so Stop cancels ctx too, and a setup that Stop
	// ends reports turn_stopped rather than whichever step it interrupted.
	// The Darwin Keychain store stops waiting on a native prompt when ctx ends;
	// the prompt itself stays on screen until the user answers it.
	// This defer runs before the one above, while turnCtx still shows only Stop.
	setupCtx, stopSetup := context.WithCancel(ctx)
	defer stopSetup()
	defer context.AfterFunc(turnCtx, stopSetup)()
	ctx = setupCtx
	defer func() {
		if sendErr != nil && !launched && turnCtx.Err() != nil && a.lifetime.Err() == nil {
			sendErr = NewError("turn_stopped", "Stopped before the reply started.")
		}
	}()

	// Re-check conversation and idempotency inside the reserved per-conversation slot.
	conv, err := a.store.GetConversation(ctx, convID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return SendChatResponse{}, NewError("not_found", "conversation not found")
		}
		return SendChatResponse{}, err
	}
	if typed && reqID != "" {
		if dupResp, ok, dErr := a.lookupDuplicateSend(ctx, convID, reqID); dErr != nil {
			return SendChatResponse{}, dErr
		} else if ok {
			return dupResp, nil
		}
	}
	// The slot keeps every other turn of the conversation out, so the open question read
	// here is the one StartTurn closes. Typed text answers it; a click must name it; a
	// follow-up turn never starts while it is open.
	var ask questionStart
	if in.followUp != nil {
		ask, err = a.followUpStart(ctx, convID)
	} else {
		ask, err = a.questionTurn(ctx, convID, in.click)
	}
	if err != nil {
		return SendChatResponse{}, err
	}
	var documents []storedDocument
	if typed {
		documents, err = a.pendingDocuments(convID, in.documentIDs)
		if err != nil {
			return SendChatResponse{}, err
		}
	}

	// Resolve target connection and enforce DA-11 destination fingerprint pinning atomically under the turn slot.
	mc, baseURL, apiKey, fp, destLabel, err := a.resolveConversationModel(ctx, conv)
	if err != nil {
		return SendChatResponse{}, err
	}
	defer func() {
		secrets.Wipe(apiKey)
	}()

	priorMsgs, err := a.store.ListMessages(ctx, convID)
	if err != nil {
		if errors.Is(err, store.ErrSequenceGap) {
			return SendChatResponse{}, NewError("corrupt_history", "conversation history sequence integrity check failed")
		}
		return SendChatResponse{}, err
	}
	// The user message takes the next seq, since the slot keeps other writers out of this
	// conversation; it is also the vault turn sequence.
	turnSeq := len(priorMsgs) + 1

	if openai.IsChatGPTPlan(mc.Preset) {
		// The stored credential is a ChatGPT sign-in; send only its current access token.
		bearer, bErr := a.chatGPTConnectionBearer(ctx, mc, baseURL, apiKey)
		secrets.Wipe(apiKey)
		if bErr != nil {
			return SendChatResponse{}, bErr
		}
		apiKey = bearer
	}

	// Build capability-bound egress endpoint before persisting so invalid state fails cleanly.
	ep, err := a.buildModelEndpoint(ctx, mc.Preset, baseURL, mc.SafeOrigin, apiKey, mc.ForwardsRemote)
	if err != nil {
		return SendChatResponse{}, mapEgressAPIError(err)
	}
	defer func() {
		if !launched {
			ep.Close()
		}
	}()
	redactor := a.buildModelRedactor(apiKey, baseURL, mc.URLInKeychain)
	var credentials []string
	if len(apiKey) > 0 {
		credentials = append(credentials, string(apiKey))
	}
	if mc.URLInKeychain {
		credentials = append(credentials, baseURL)
	}
	secrets.Wipe(apiKey)
	apiKey = nil
	// A configured credential typed into the chat is blocked here, before the vault or the
	// turn is written; the user screen blocks it as well.
	if typed && screen.ContainsExtraSecret(text, credentials) {
		return SendChatResponse{}, NewError("input_blocked", "Blocked before sending: message contains the API key or private server address of this model connection. Remove it and retry.")
	}

	hosted := modelIsRemote(mc.ForwardsRemote, baseURL)
	detector, requireDetector, closeDetector, err := a.privacyDetector(ctx, hosted)
	if err != nil {
		if apiErr, ok := mapDetectorError(err); ok {
			return SendChatResponse{}, apiErr
		}
		return SendChatResponse{}, err
	}
	privacyMode := thread.DeterminePrivacyMode(hosted, requireDetector)
	defer func() {
		if !launched {
			closeDetector()
		}
	}()
	savedNames, err := a.store.ListENSNames(ctx, convID)
	if err != nil {
		return SendChatResponse{}, err
	}
	// A reply keeps only the [NAME_N] handles that the turn records below, so the screen can
	// always show the name.
	turnNames := map[string]bool{}
	opts := userScreen{
		mode:         privacyMode,
		labelChoices: choices,
		askFirst:     true,
		knownName:    func(h string) bool { return turnNames[h] },
		live:         true,
		priorContext: assistantIdentifierCue(priorMsgs, text),
	}
	defer func() {
		if !launched {
			a.vaults.release(convID)
		}
	}()
	var (
		coord       *thread.Coordinator
		res         screen.UserResult
		screenInput string
		link        *paymentLink
		typedNames  []string
		addedNames  []store.ENSName
		mentioned   map[string]string
		chosen      map[string]string
		assets      []string
		screenMs    int64
		paste       pasteInfo
	)
	if typed {
		effectiveText := text
		if effectiveText == "" && len(documents) > 0 {
			effectiveText = "Please inspect the attached document."
		}
		if screenInput, link, err = a.rewritePaymentLink(ctx, effectiveText); err != nil {
			return SendChatResponse{}, err
		}
		if link != nil && link.refusal != "" {
			return SendChatResponse{}, NewError("invalid_payment_link", link.refusal)
		}
		screenInput, typedNames, addedNames, mentioned = maskENSNames(convID, screenInput, savedNames)
		// Go records each typed amount with what the user typed around it in every mode, and a
		// hosted model sees it as a reference (spec 7.2).
		if assets, err = allowedAssets(); err != nil {
			return SendChatResponse{}, err
		}
		opts.typedAmounts = func(t string) []screen.TypedAmount { return screen.TypedAmounts(t, assets) }
		// A bare payment amount, as in "Pay Ram 5", takes the payment asset the user saved to
		// memory when exactly one applies (DA-125, Proposed). When answering an open amount
		// question ("How much USDC?"), a bare numeric reply ("250", "make it 6") binds to the
		// question's single unambiguous listed asset (Eval #3).
		if privacyMode.MasksAmounts() {
			memHook := a.rememberedAmountFunc(ctx, assets, a.priorPayeeHandles(ctx, convID))
			var askAsset string
			if ask.inherits() {
				askAsset = askAmountAsset(ask.question, priorMsgs, assets)
			}
			switch {
			case memHook != nil && askAsset != "":
				opts.rememberedAmount = func(t string, payeeAddress func(string) (string, bool)) (screen.TypedAmount, bool) {
					if ta, ok := memHook(t, payeeAddress); ok {
						return ta, true
					}
					return screen.BareAmountAnswer(t, assets, askAsset)
				}
			case memHook != nil:
				opts.rememberedAmount = memHook
			case askAsset != "":
				opts.rememberedAmount = func(t string, _ func(string) (string, bool)) (screen.TypedAmount, bool) {
					return screen.BareAmountAnswer(t, assets, askAsset)
				}
			}
		}
		// What only pasted text gives is outside data (paste provenance, Proposal).
		if len(in.pasted) > 0 {
			saved, err := a.savedLabels(ctx)
			if err != nil {
				return SendChatResponse{}, err
			}
			excluded, err := a.pasteExcluded(ctx)
			if err != nil {
				return SendChatResponse{}, err
			}
			paste = pasteProvenance(text, in.pasted, link, saved, choices, assets, excluded)
			opts.pastedAddress = paste.pastedAddress
			opts.pastedURL = paste.pastedURL
			opts.pastedAmount = paste.pastedAmount
			opts.typedPart, opts.pastedPart = paste.typed, paste.pasted
		}
		screenStart := a.clock()
		coord, res, err = a.screenUserTurnWith(ctx, convID, turnSeq, screenInput, credentials, detector, requireDetector, opts)
		screenMs = a.clock().Sub(screenStart).Milliseconds()
		if err != nil {
			return SendChatResponse{}, err
		}
		// A name that may mean more than one saved contact is answered in Go, before any turn,
		// message, detector or model call (DA-39, Proposed). The deferred cleanup releases the
		// slot, and an open question stays open.
		var choice *ContactChoiceView
		if choice, chosen, err = a.contactChoice(ctx, res, in.choices); err != nil {
			return SendChatResponse{}, err
		}
		if choice != nil {
			return SendChatResponse{ConversationID: convID, ContactChoice: choice}, nil
		}
		if res.Text == "" {
			// The screen stopped for a choice that contactChoice did not ask: send nothing.
			return SendChatResponse{}, NewError("invalid_params", choiceMismatch)
		}
	} else if coord, err = a.clickTurnCoordinator(ctx, convID, turnSeq, credentials, detector, requireDetector, opts); err != nil {
		return SendChatResponse{}, err
	}
	// modelText is what storage and the model get. screened is the exact form for Go
	// parsers, with the typed digits written back. A click has neither.
	modelText := res.Text
	screened := coord.ExactText(modelText)
	// A compaction that runs after the conversation's last turn ends first, so the history
	// read here is the one it left (conversation_context.go).
	if err := a.waitContext(ctx, convID); err != nil {
		return SendChatResponse{}, err
	}
	convContext := a.latestContext(ctx, convID)
	prior, err := a.replayPriors(ctx, convID, contextThrough(convContext), ask.closed())
	if err != nil {
		return SendChatResponse{}, err
	}

	inventory, err := a.buildInventory(ctx, coord, screened)
	if err != nil {
		return SendChatResponse{}, err
	}
	ingress := IngressTurn{ScreenedText: modelText, Spans: res.Spans, Inventory: inventory}
	// A typed ENS name stays its [NAME_N] handle for the model, and a tool resolves it when
	// it runs (spec 10.3).
	convPrivate := conv.PrivateRead || ask.carry().PrivateRead
	convUntrusted := conv.UntrustedIngested || anyTainted(prior)
	scope := toolScope{api: a, privacy: coord, out: newResultBuilder(privacyMode, coord, turnSeq), turnID: turnID, convID: convID, screened: screened, seq: turnSeq, credentials: credentials, ingress: ingress, link: link, names: mentioned, documents: documents, priorTainted: convUntrusted, convPrivate: convPrivate, convUntrusted: convUntrusted, priorAssistantText: lastAssistantText(priorMsgs)}
	var bindings []store.AliasBinding
	if typed {
		scope.typedText, scope.typedRaw = res, screenInput
		scope.typedAmounts = typedAmountsIn(coord, modelText, screened, assets)
		// The screen names the amount that took a remembered asset (DA-125, Proposed), for
		// this turn only: the vault keeps no asset for it.
		for i := range scope.typedAmounts {
			if t := &scope.typedAmounts[i]; res.RememberedAmount != "" && t.Handle == res.RememberedAmount {
				t.Asset, t.Remembered = res.RememberedAsset, true
				scope.out.rememberedAmount, scope.out.rememberedAsset = t.Handle, t.Asset
			}
		}
		// Go, not the page, decides which amounts were spoken: from the transcripts it recorded.
		scope.spokenAmounts = a.spokenAmountsFor(text)
		scope.paste = paste
		// The screen's spans index screenInput, the text after the link and name rewrites.
		if bindings, err = scope.bindTurnAliases(ctx, screenInput, chosen); err != nil {
			return SendChatResponse{}, err
		}
	}
	names := nameBindings(append(savedNames, addedNames...), screened)
	for _, n := range names {
		turnNames[n.Alias] = true
	}
	bindings = append(bindings, names...)
	scope.setProtectedSpans(screenInput)
	scope.protected = append(scope.protected, typedNames...)
	if typed {
		scope.requestRecipients = extractRequestRecipients(modelText, scope.aliasBindings)
	}
	if ask.inherits() {
		scope.continueRequest(ask.scope, ask.questionKind(), ask.chosenToken, typed)
	}
	if err := scope.loadDialog(ctx, convID); err != nil {
		return SendChatResponse{}, NewError("tool_configuration", "The latest payment state could not be loaded.")
	}
	catalog, err := scope.catalog(ctx)
	if err != nil {
		return SendChatResponse{}, NewError("tool_configuration", "The local tool configuration could not be loaded.")
	}
	baseProfile := profileForConnection(mc)
	if a.jsonWire {
		baseProfile = model.JSONFallback()
	}
	effort := model.NormalizeEffort(string(in.effort))
	profile := baseProfile.WithEffort(effort)
	systemPrompt := systemPromptForEffort(turn.SystemPrompt(), effort)
	catalogBytes, err := catalog.Bytes()
	if err != nil {
		return SendChatResponse{}, err
	}
	specsBytes, err := catalog.SpecsJSON()
	if err != nil {
		return SendChatResponse{}, err
	}
	configHash := turn.ConfigHashOf(systemPrompt, catalogBytes, string(profile.Wire), fp)

	// The block is built once, stored with the turn, and sent after the screened text.
	scope.explainOnly = conv.ExplainOnly
	// The page text a turn may read is sized to the model's context window (pageBudget).
	// A window the provider stated in a refusal wins over the profile's: the provider's limit is
	// the real one, and a larger profile window would keep near-window compaction from firing.
	window := profile.Tokens.ContextWindow
	if w := a.contextWindow(mc.ID, mc.ModelID); w > 0 {
		window = w
	}
	scope.contextWindow = window
	environment := scope.environment(ctx, convID)

	nowMs := a.clock().UnixMilli()
	start := store.TurnStart{
		ConversationID: convID,
		User: store.Message{
			Role:        store.RoleUser,
			TurnID:      turnID,
			RequestID:   reqID,
			Text:        text,
			Status:      store.StatusComplete,
			CreatedAtMs: nowMs,
			UpdatedAtMs: nowMs,
		},
		Assistant: store.Message{
			Role:        store.RoleAssistant,
			TurnID:      turnID,
			Status:      store.StatusStreaming,
			CreatedAtMs: nowMs,
			UpdatedAtMs: nowMs,
		},
		Turn:  &store.NewTurn{ConfigHash: configHash, ScreenedUserText: modelText, Environment: environment, AliasBindings: bindings, NewENSNames: addedNames},
		Close: ask.close,
	}
	ingressMs := nowMs - entered.UnixMilli()
	start.Turn.Diagnostics = &store.NewTurnDiagnostics{
		Turn: store.TurnDiagnostics{
			TriggerKind:     ask.kind.Name(),
			PrivacyMode:     string(privacyMode),
			ProfileName:     profile.Name,
			BuildRevision:   buildRevision(),
			Stream:          mc.StreamEnabled,
			ExplainOnly:     conv.ExplainOnly,
			MaxModelSteps:   profile.Budgets.MaxModelSteps,
			MaxToolCalls:    profile.Budgets.MaxToolCalls,
			MaxCallsPerStep: profile.MaxCallsPerStep,
			IngressMs:       &ingressMs,
			ScreenMs:        &screenMs,
		},
		Snapshot: store.ConfigSnapshot{
			SystemPrompt:           systemPrompt,
			CatalogJSON:            string(catalogBytes),
			SpecsJSON:              string(specsBytes),
			Wire:                   string(profile.Wire),
			DestinationFingerprint: fp,
			ModelID:                mc.ModelID,
		},
	}
	if ask.kind == turn.TurnEvent {
		start.Turn.Diagnostics.Budgets = followUpBudgets
	}
	if conv.DestinationFingerprint == "" {
		start.Bind = &store.ConversationBinding{ConnectionID: mc.ID, Fingerprint: fp, Label: destLabel}
	}
	if in.followUp != nil {
		start.FollowUp = &store.FollowUpClaim{EventID: in.followUp.eventID}
	}
	started, err := a.store.StartTurnEvents(ctx, start)
	userMsg, assistantMsg := started.User, started.Assistant
	if err != nil {
		switch {
		case errors.Is(err, store.ErrDuplicateRequest):
			if dupResp, ok, dErr := a.lookupDuplicateSend(ctx, convID, reqID); dErr != nil {
				return SendChatResponse{}, dErr
			} else if ok {
				return dupResp, nil
			}
		case errors.Is(err, store.ErrDestinationChanged):
			return SendChatResponse{}, NewError("conversation_read_only", "model endpoint or model ID changed since this conversation began; start a new conversation")
		case errors.Is(err, store.ErrNotFound):
			return SendChatResponse{}, NewError("not_found", "conversation not found")
		case errors.Is(err, store.ErrQuestionClosed):
			return SendChatResponse{}, errQuestionClosed
		case errors.Is(err, store.ErrNoFollowUp):
			return SendChatResponse{}, errFollowUpUnavailable
		}
		return SendChatResponse{}, err
	}
	events := make([]string, 0, len(started.Events))
	for _, e := range started.Events {
		events = append(events, e.ModelText)
	}
	reveal, revealErr := a.newTurnRevealer(ctx, coord, start.Turn.AliasBindings)
	if revealErr != nil {
		logCause("chat-display-labels", revealErr)
	}
	for i := range documents {
		// Reload so we never clobber a background read that finished after pendingDocuments.
		if latest, lErr := a.loadDocument(documents[i].ID); lErr == nil {
			documents[i] = latest
		}
		documents[i].TurnID = turnID
		if documents[i].State == documentAttached {
			documents[i].State = documentReading
		}
		if err := a.saveDocument(documents[i]); err != nil {
			return SendChatResponse{}, err
		}
	}
	t := turn.Turn{
		ID:                  turnID,
		ConversationID:      convID,
		AssistantMessageID:  assistantMsg.ID,
		ModelID:             mc.ModelID,
		Stream:              mc.StreamEnabled,
		LocalModel:          localModelKey(baseURL),
		CallTimeout:         profile.Budgets.CallTimeout,
		TurnTimeout:         profile.Budgets.TurnTimeout,
		MaxModelSteps:       profile.Budgets.MaxModelSteps,
		MaxToolCalls:        profile.Budgets.MaxToolCalls,
		WebMaxModelSteps:    profile.Budgets.WebMaxModelSteps,
		WebMaxToolCalls:     profile.Budgets.WebMaxToolCalls,
		Catalog:             catalog,
		Prior:               prior,
		MaxCallsPerStep:     profile.MaxCallsPerStep,
		Kind:                ask.kind,
		Carry:               ask.carry(),
		ConvPrivate:         convPrivate,
		ConvUntrusted:       convUntrusted,
		Events:              events,
		UserText:            modelText,
		TurnSeq:             userMsg.Seq,
		Environment:         environment,
		ExplainOnly:         conv.ExplainOnly,
		ContextWindow:       window,
		Compaction:          a.compactionOf(convID, contextVersion(convContext)),
		ConversationContext: contextText(convContext),
		// A context-length refusal states a window during the turn, and it is kept at once
		// (migration 0055). A models listing states one at activation (ActivateModel, DA-124).
		OnContextWindow: func(w int) {
			scope.contextWindow = w
			a.rememberContextWindow(mc.ID, mc.ModelID, w)
		},
		CacheKey:     promptCacheKey(convID),
		SystemPrompt: systemPrompt,
		ProposalText: func() string { return scope.proposalText() },
		Step: func(ctx context.Context, req model.Request, onText func(string)) (model.Outcome, error) {
			out, err := a.modelAdapter.Step(ctx, ep, mc.Preset, baseURL, profile, req, onText, redactor)
			// Explain Only permits standing rules for model billing.
			var payReq *openai.PaymentRequiredError
			if ask.kind != turn.TurnEvent && errors.As(err, &payReq) && payReq.RequestURL != "" {
				payer := a.newX402Payer(store.X402KindModel, baseURL, conv.ExplainOnly)
				if sig, payErr := payer.Pay(ctx, payReq.RequestURL, payReq.Header); payErr != nil {
					logCause("x402", payErr)
					payReq.Reason = x402Reason(payErr)
				} else {
					retryCtx, payment := egress.WithPaymentRetry(ctx, payReq.RequestURL, sig)
					out, err = a.modelAdapter.Step(retryCtx, ep, mc.Preset, baseURL, profile, req, onText, redactor)
					payer.Settled(ctx, payReq.RequestURL, payment.Response, payment.StatusCode >= 200 && payment.StatusCode <= 299)
				}
			}
			return out, err
		},
		ScreenReply: func(ctx context.Context, text string) (string, error) {
			return screenReply(ctx, coord, turnSeq, text)
		},
		Classify: classifyModelError,
		Sink:     chatSink{a: a, convID: convID, turnID: turnID, messageID: assistantMsg.ID, reveal: reveal},
	}
	if ask.kind == turn.TurnEvent {
		followUpBudget(&t, started.FollowUps)
	}

	a.rememberTurnStart(turnID, t.Compaction, window, contextVersion(convContext))
	mem := compactionCall{convID: convID, mc: mc, baseURL: baseURL, ep: ep, redactor: redactor, profile: baseProfile, catalog: catalog,
		window: contextPlanWindow(window, hosted), credentials: credentials}
	launched = true
	go func() {
		defer close(active.done)
		// A request that would reach the window's foreground share compacts the chat before
		// its first step; the turn then sends the new conversation context and the turns it kept.
		mem.entries = coord.Snapshot().Entries
		mem.step = func(label string) { t.Sink.Step(turn.NoticeModel, label) }
		cur := turn.Current{TurnSeq: t.TurnSeq, Events: t.Events, UserText: t.UserText, Environment: t.Environment}
		if m, kept, ok := a.compactBeforeTurn(turnCtx, mem, convContext, t.Prior, cur); ok {
			t.ConversationContext, t.Prior, t.Compaction = m.Text, kept, turn.CompactionState{}
			a.rememberTurnStart(turnID, t.Compaction, window, m.Version)
		}
		// A saved draft waits for the user: nothing reviews or pays it after the turn.
		// Wait for any attached documents to finish reading before the model's first step,
		// then refresh [Environment] so page counts and read/failed state are accurate.
		if len(documents) > 0 {
			scope.documents, _ = a.readSentDocuments(turnCtx, t.Sink, documents)
			if turnCtx.Err() == nil {
				t.Environment = scope.environment(turnCtx, convID)
				if err := a.store.UpdateTurnEnvironment(turnCtx, turnID, t.Environment); err != nil {
					logCause("turn environment update", err)
				}
			}
		}
		final := a.engine.Run(turnCtx, t)
		a.rememberCompaction(turnID, final.Compaction)
		if scope.offersCreated > 0 {
			fctx, stop := context.WithTimeout(context.WithoutCancel(a.lifetime), eventWriteTimeout)
			if err := a.store.BindPaymentOffersToMessage(fctx, turnID, strconv.FormatInt(assistantMsg.ID, 10)); err != nil {
				logCause("bind payment offers", err)
			}
			stop()
		}
		if final.ConvPrivate || final.ConvUntrusted {
			fctx, stop := context.WithTimeout(context.WithoutCancel(a.lifetime), eventWriteTimeout)
			if err := a.store.MarkConversationFlags(fctx, convID, final.ConvPrivate, final.ConvUntrusted); err != nil {
				logCause("conversation flags", err)
			}
			stop()
		}
		// Read before the slot frees, so the next turn's probes are not counted.
		probes, probesErr := a.readProbeCountEnd(turnCtx, convID)
		turnCanceled := turnCtx.Err() != nil
		cancel()
		// A user turn's chat may compact after it, on its own goroutine (compactAfterTurn): it
		// keeps the turn's endpoint, and the next turn waits for it before it reads history.
		// It never runs on this goroutine, since the page may send the next message from
		// chat.done.
		if !active.event && !active.preempted.Load() && !turnCanceled &&
			(final.State == store.TurnAnswered || final.State == store.TurnProposed) {
			mem.entries, mem.step = coord.Snapshot().Entries, nil
			a.compactInBackground(mem, ep)
		} else {
			ep.Close()
		}
		closeDetector()
		a.vaults.release(convID)
		if active.event {
			fctx, stop := context.WithTimeout(context.WithoutCancel(a.lifetime), eventWriteTimeout)
			if err := a.store.FinishFollowUps(fctx, turnID); err != nil {
				logCause("follow-up", err)
			}
			stop()
		}
		// The page may send the next message as soon as it sees chat.done, so the turn
		// frees its slot before it posts chat.done.
		freeSlot()
		if a.notifier != nil {
			a.notifier.Notify(Notice{
				Kind: "chat.done",
				Payload: ChatDoneNotice{
					ConversationID:     convID,
					TurnID:             turnID,
					MessageID:          assistantMsg.ID,
					Status:             string(final.Status),
					ErrorCode:          final.Code,
					ErrorMessage:       final.Message,
					HistoryWriteFailed: final.FinalWriteFailed,
					WriteFailures:      final.WriteFailures,
					Text:               reveal.done(final.Text),
					State:              string(final.State),
				},
			})
		}
		// A write before chat.done would hold back the page's next message.
		if probesErr == nil {
			a.recordProbeCountEnd(turnCtx, turnID, probes)
		}
		// Follow-ups that waited behind this turn start now, unless a user turn or a delete
		// stopped it.
		if !active.preempted.Load() {
			a.kickFollowUp(convID)
		}
	}()
	if in.followUp != nil && a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "chat.follow_up", Payload: ChatFollowUpNotice{ConversationID: convID, TurnID: turnID}})
	}

	return SendChatResponse{
		ConversationID:   convID,
		TurnID:           turnID,
		UserMessage:      toMessageView(userMsg),
		AssistantMessage: toMessageView(assistantMsg),
		Deduplicated:     false,
	}, nil
}

// reserveTurn takes the conversation's turn slot for active. A user turn first stops a running
// follow-up turn and waits for its end, since the user turn's request carries that turn's
// events (spec 11.5). Any other running turn refuses the start.
func (a *API) reserveTurn(ctx context.Context, convID string, active *activeTurn, preempt bool) error {
	for {
		a.turnsMu.Lock()
		cur, busy := a.activeTurns[convID]
		if !busy {
			a.activeTurns[convID] = active
			a.turnsMu.Unlock()
			return nil
		}
		a.turnsMu.Unlock()
		if !preempt || !cur.event {
			return NewError("turn_in_progress", "a reply is already generating in this conversation")
		}
		cur.preempted.Store(true)
		cur.cancel()
		select {
		case <-cur.done:
		case <-ctx.Done():
			// The stopped turn's end starts no follow-up, and this start gives up, so the
			// pending follow-ups start once that turn ended.
			a.kickFollowUpAfter(convID, cur.done)
			return ctx.Err()
		}
	}
}

// conversationMode is the privacy mode of the model that a conversation is pinned to (DA-11),
// for model text that Go writes outside a turn, such as an app event. It reads no secret: the
// connection's origin says whether the model runs on this Mac. A conversation whose pinned
// connection cannot be read counts as hosted, so its text never holds more than
// hosted_strict allows.
func (a *API) conversationMode(ctx context.Context, convID string) (thread.PrivacyMode, error) {
	conv, err := a.store.GetConversation(ctx, convID)
	if err != nil {
		return "", err
	}
	remote := true
	if conv.DestinationFingerprint != "" && conv.OriginalConnectionID != "" {
		mc, err := a.store.GetModelConnection(ctx, conv.OriginalConnectionID)
		switch {
		case err == nil:
			remote = modelIsRemote(mc.ForwardsRemote, mc.SafeOrigin) || isHostedOrigin(conv.DestinationLabel)
		case !errors.Is(err, store.ErrNotFound):
			return "", err
		}
	}
	det, err := a.store.GetDetectorConfig(ctx)
	if err != nil {
		return "", err
	}
	return thread.DeterminePrivacyMode(remote, det.LocalChats || a.detectorOverride != nil), nil
}

// writeEvent builds an event's model text through the result builder in the mode of the
// conversation's pinned model, holding the conversation's vault (liveVaults), and inserts the
// event once. The text is fixed from then on and replays as stored, like a tool result: it
// can reach only the destination the conversation is pinned to, which a local_standard text
// shares with the model on this Mac it was written for. A settlement that this app run saw
// waits for a follow-up turn, for a model on this Mac and a hosted one alike (spec 11.5). It returns the follow-up state the event was written with.
func (a *API) writeEvent(ctx context.Context, row store.Event, facts eventFacts, live bool) (store.FollowUpState, bool, error) {
	mode, err := a.conversationMode(ctx, row.ConversationID)
	if err != nil {
		return "", false, err
	}
	// Local and hosted models both follow up on their own (spec 11.5).
	row.FollowUpState = followUpAtWrite(facts.kind, live, true)
	seq, err := a.store.LatestTurnSeq(ctx, row.ConversationID)
	if err != nil {
		return "", false, err
	}
	var inserted bool
	err = a.vaults.with(row.ConversationID, func() (*thread.Coordinator, error) {
		return a.openCoordinator(ctx, row.ConversationID, nil, nil, false, userScreen{mode: mode})
	}, func(coord *thread.Coordinator) error {
		text, err := newResultBuilder(mode, coord, seq).event(ctx, facts)
		if err != nil {
			return err
		}
		row.ModelText = text
		inserted, err = a.store.InsertEvent(ctx, row)
		return err
	})
	return row.FollowUpState, inserted, err
}

// replayPriors returns the conversation's recorded turns for turn.Project, in turn order,
// exactly as stored: the events each turn carries, screened user text, environment block,
// steps and assistant text (turn.Priors, which the offline replay shares). No screen or
// detector runs on them again: the conversation is bound to one destination (DA-11), which
// already received these bytes. Messages from before turns were recorded hold unscreened
// text, so they stay in the UI and never reach a model.
//
// closed, when set, is the result that the turn's StartTurn writes for the call of the
// question it closes. The history then reads as StartTurn commits it, so this turn's first
// request and every later replay send the same bytes.
// The turns up to afterSeq are the ones the chat's conversation context covers; they are not read.
func (a *API) replayPriors(ctx context.Context, convID string, afterSeq int, closed *closedCall) ([]turn.Prior, error) {
	recorded, err := a.store.ListTurnsAfter(ctx, convID, afterSeq)
	if err != nil {
		return nil, err
	}
	events, err := a.store.ListEvents(ctx, convID)
	if err != nil {
		return nil, err
	}
	// Card replies of an earlier build were stored as local turns, and a trigger turn has no
	// model call (Proposal DA-111); neither reaches a model. Its draft reaches the model as an event.
	kept := recorded[:0:0]
	for _, r := range recorded {
		if r.ConfigHash != legacyLocalCardTurn && r.ConfigHash != store.TriggerTurn {
			kept = append(kept, r)
		}
	}
	recorded = kept
	prior, err := turn.PriorsAfter(recorded, events, func(turnID string) ([]store.TurnStep, error) { return a.store.ListTurnSteps(ctx, turnID) }, afterSeq)
	if err != nil || closed == nil {
		return prior, err
	}
	for i, r := range recorded {
		if r.ID != closed.turnID {
			continue
		}
		for j, st := range prior[i].Steps {
			if st.Kind == store.StepTool && st.CallID == closed.callID && st.ResultJSON == "" {
				prior[i].Steps[j].ResultJSON = closed.result
			}
		}
	}
	return prior, nil
}

// screenUserTurn opens the conversation's privacy coordinator, binds [MY_WALLET] when a
// wallet is set, and screens text: a secret blocks the send before the turn is written,
// and addresses, URLs and known transaction hashes become handles. credentials are the
// configured key and secret URL, scrubbed from the reply if the model echoes them.
func (a *API) screenUserTurn(ctx context.Context, convID string, turnSeq int, text string, credentials []string, detector thread.Detector, requireDetector bool) (*thread.Coordinator, string, error) {
	coord, res, err := a.screenUserTurnResult(ctx, convID, turnSeq, text, credentials, detector, requireDetector)
	return coord, res.Text, err
}

// screenUserTurnResult is screenUserTurn that returns the whole screen result, spans included.
func (a *API) screenUserTurnResult(ctx context.Context, convID string, turnSeq int, text string, credentials []string, detector thread.Detector, requireDetector bool) (*thread.Coordinator, screen.UserResult, error) {
	return a.screenUserTurnWith(ctx, convID, turnSeq, text, credentials, detector, requireDetector, userScreen{})
}

// userScreen holds the per-turn options of the user screen. typedAmounts finds the typed
// amounts to record (thread.Config), labelChoices are the user's contact choices, and askFirst
// stops the screen before the detector while a choice is open (thread.UserTurn). knownName
// says which [NAME_N] handles a reply may keep; nil allows every name of the conversation.
// live registers the coordinator as the vault of the conversation's running turn (liveVaults).
type userScreen struct {
	mode         thread.PrivacyMode
	typedAmounts func(string) []screen.TypedAmount
	// rememberedAmount binds a bare payment amount to the asset memory gives (DA-125).
	rememberedAmount func(string, func(string) (string, bool)) (screen.TypedAmount, bool)
	labelChoices     map[string]string
	askFirst         bool
	knownName        func(handle string) bool
	live             bool
	priorContext     string
	// pastedAddress masks a pasted address as external (DA-135).
	pastedAddress func(core.Address) bool
	// pastedURL masks a pasted URL as external (DA-135, DA-136).
	pastedURL func(string) bool
	// pastedAmount marks a pasted amount in the vault so provenance holds across turns (DA-135).
	pastedAmount func(string) bool
	// typedPart and pastedPart split the text into what the user typed and what they pasted.
	typedPart, pastedPart string
}

func lastAssistantText(msgs []store.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == store.RoleAssistant && strings.TrimSpace(msgs[i].Text) != "" {
			return msgs[i].Text
		}
	}
	return ""
}

func hasFourDigitToken(s string) bool {
	run := 0
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] >= '0' && s[i] <= '9' {
			run++
			continue
		}
		if run >= 4 {
			return true
		}
		run = 0
	}
	return false
}

// assistantIdentifierCue inspects the previous assistant message locally in Go and returns a
// fixed, history-free cue ("Account number:\n" or "Order number:\n") when the assistant
// asked for a private identifier and the user's current message contains a bare 4+ digit
// number (F2). No words from conversation history are ever sent to the privacy detector.
func assistantIdentifierCue(msgs []store.Message, userText string) string {
	if !hasFourDigitToken(userText) {
		return ""
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != store.RoleAssistant {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(msgs[i].Text))
		if lower == "" {
			continue
		}
		asks := strings.Contains(lower, "?") ||
			strings.Contains(lower, "provide") || strings.Contains(lower, "share") ||
			strings.Contains(lower, "enter") || strings.Contains(lower, "confirm") ||
			strings.Contains(lower, "what is") || strings.Contains(lower, "which") ||
			strings.Contains(lower, "give me") || strings.Contains(lower, "tell me")
		if !asks {
			return ""
		}
		for _, kw := range []string{"order", "invoice", "tracking", "confirmation", "receipt", "ticket", "claim", "folio", "case", "reference"} {
			if strings.Contains(lower, kw) {
				return "Order number:\n"
			}
		}
		for _, kw := range []string{"account", "verification", "security", "routing", "iban", "pin", "code", "member", "customer", "policy", "number", " id", "ssn", "passport"} {
			if strings.Contains(lower, kw) {
				return "Account number:\n"
			}
		}
		return ""
	}
	return ""
}

// openCoordinator opens the conversation's privacy coordinator with the per-turn options of
// opts, before any text is screened.
func (a *API) openCoordinator(ctx context.Context, convID string, credentials []string, detector thread.Detector, requireDetector bool, opts userScreen) (*thread.Coordinator, error) {
	var excluded []core.Address
	for _, id := range core.AllowedChains() {
		reg, err := registry.Load(id)
		if err != nil {
			return nil, err
		}
		excluded = append(excluded, reg.VaultExclusionAddresses()...)
	}
	knownName := opts.knownName
	if knownName == nil {
		knownName = a.knownENSName(convID)
	}
	open := func() (*thread.Coordinator, error) {
		return thread.Open(ctx, a.store, convID, thread.Config{
			Mode:              opts.mode,
			ExcludedAddresses: excluded,
			Clock:             a.clock,
			ExtraSecrets:      func() []string { return credentials },
			Detector:          detector,
			RequireDetector:   requireDetector,
			Policy:            a.detectionPolicyFor(ctx),
			SavedLabels:       a.savedLabels,
			TypedAmounts:      opts.typedAmounts,
			RememberedAmount:  opts.rememberedAmount,
			LabelChoices:      opts.labelChoices,
			KnownName:         knownName,
			HostVerdict:       a.hostVerdict,
		})
	}
	if opts.live {
		return a.vaults.register(convID, open)
	}
	return open()
}

// clickTurnCoordinator opens the coordinator of an answer turn that a click started, or of a
// follow-up turn: there is no text to screen, and [MY_WALLET] binds as a typed turn binds it.
func (a *API) clickTurnCoordinator(ctx context.Context, convID string, turnSeq int, credentials []string, detector thread.Detector, requireDetector bool, opts userScreen) (*thread.Coordinator, error) {
	coord, err := a.openCoordinator(ctx, convID, credentials, detector, requireDetector, opts)
	if err != nil {
		return nil, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return nil, err
	}
	if ws != nil {
		if _, err := coord.BindWallet(ctx, ws.Address, turnSeq); err != nil {
			return nil, err
		}
	}
	return coord, nil
}

// screenUserTurnWith is screenUserTurnResult with the per-turn options of opts.
func (a *API) screenUserTurnWith(ctx context.Context, convID string, turnSeq int, text string, credentials []string, detector thread.Detector, requireDetector bool, opts userScreen) (*thread.Coordinator, screen.UserResult, error) {
	coord, err := a.openCoordinator(ctx, convID, credentials, detector, requireDetector, opts)
	if err != nil {
		return nil, screen.UserResult{}, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return nil, screen.UserResult{}, err
	}
	turnOpts := thread.UserTurn{
		AskFirst:      opts.askFirst,
		PriorContext:  opts.priorContext,
		PastedAddress: opts.pastedAddress,
		PastedURL:     opts.pastedURL,
		PastedAmount:  opts.pastedAmount,
		TypedPart:     opts.typedPart,
		PastedPart:    opts.pastedPart,
	}
	if ws != nil {
		turnOpts.Wallet = ws.Address
	}
	res, err := coord.ScreenNewUserTurn(ctx, turnSeq, text, turnOpts)
	if err != nil {
		var blocked *screen.SecretBlockedError
		switch {
		case errors.As(err, &blocked):
			return nil, screen.UserResult{}, NewError("input_blocked", blocked.UserMessage)
		case errors.Is(err, screen.ErrSecretBlocked):
			return nil, screen.UserResult{}, NewError("input_blocked", "Blocked before sending: message triggered the privacy screen. Remove sensitive material and retry.")
		case errors.Is(err, screen.ErrInvalidText):
			return nil, screen.UserResult{}, NewError("invalid_params", "message contains characters that cannot be sent")
		case errors.Is(err, screen.ErrAmountTooLong):
			return nil, screen.UserResult{}, NewError("invalid_params", "An amount in the message has more than 64 characters.")
		case errors.Is(err, core.ErrInvalidChecksum):
			return nil, screen.UserResult{}, NewError("input_blocked", "Blocked before sending: an address in the message fails its EIP-55 checksum, so it may be mistyped. Copy the address again and retry.")
		}
		if apiErr, ok := mapDetectorError(err); ok {
			return nil, screen.UserResult{}, apiErr
		}
		return nil, screen.UserResult{}, err
	}
	return coord, res, nil
}

// rpcLimitExceededCode is the JSON-RPC error code some providers use for a
// rate limit. alloy's retry policy treats it as one (ErrorPayload::is_retry_err
// in alloy-rs/alloy crates/json-rpc/src/response/error.rs, checked 2026-11-27).
const rpcLimitExceededCode = -32005

// classifyToolError names chain read failures that the user can wait out. A tool
// result carries them as network_busy. The messages name no host.
func (a *API) classifyToolError(ctx context.Context, err error) (string, string) {
	// openChain maps the error of its first read with mapChainAPIError, which
	// drops the cause, so the codes it maps to count as well.
	var mapped string
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		mapped = apiErr.Code
	}
	if mapped == errTorNotReady.Code || mapped == "helios_not_ready" {
		// Both messages are fixed sentences that name no address.
		return mapped, apiErr.Message
	}
	var rem *rpc.RemoteError
	if errors.Is(err, rpc.ErrRateLimited) || mapped == "rate_limited" || (errors.As(err, &rem) && rem.Code == rpcLimitExceededCode) {
		return "rpc_rate_limited", "Your network provider is limiting requests right now. Wait a minute and ask again, or choose another network in Settings."
	}
	stale := errors.Is(err, read.ErrStale) || mapped == "rpc_stale_head"
	remote := errors.Is(err, rpc.ErrRemote) || mapped == "rpc_remote_error"
	if (stale || remote) && a.heliosIncluded(ctx) {
		return "helios_behind", "Checking chain data on this Mac has not caught up with the network yet. Ask again in a minute."
	}
	if stale {
		return "rpc_stale_head", "Your network provider sent chain data that is too old to use. Ask again in a minute, or choose another network in Settings."
	}
	return "", ""
}

// heliosIncluded reports whether bundled Helios checks chain reads: it is on
// and the active network is Sepolia, the only chain it checks. A Helios the
// user runs is the active network itself, so its failures read as the network
// provider's.
func (a *API) heliosIncluded(ctx context.Context) bool {
	if a.executionStore == nil || a.store == nil {
		return false
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil || cfg.HeliosMode != store.ModeIncluded {
		return false
	}
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return false
	}
	active, ok := a.activeProfile(ctx, settings)
	return ok && active.ChainID == core.Sepolia
}

// screenReply screens final model text through the coordinator. The text already holds the
// adapter's redaction marker where it removed a secret; the screen treats any bracketed
// marker in model text as forged and would defuse it, so the text is screened around it.
func screenReply(ctx context.Context, coord *thread.Coordinator, turnSeq int, text string) (string, error) {
	parts := strings.Split(text, openai.RedactedSecretPlaceholder)
	for i, part := range parts {
		if part == "" {
			continue
		}
		res, err := coord.ScreenModelReply(ctx, turnSeq, part)
		if err != nil {
			return "", err
		}
		parts[i] = res.Text
	}
	return strings.Join(parts, openai.RedactedSecretPlaceholder), nil
}

// promptCacheKey is the conversation's key for providers that route prompt caching by key
// (prompt_cache_key). It is a hash, so it names no conversation outside this app, and it
// differs for every conversation.
func promptCacheKey(convID string) string {
	sum := sha256.Sum256([]byte("verity-prompt-cache-v1|" + convID))
	return "verity-" + hex.EncodeToString(sum[:12])
}

// contextWindow returns the context window that the provider of a connection and model
// stated in an earlier turn, or 0.
func (a *API) contextWindow(connectionID, modelID string) int {
	key := connectionID + "\x00" + modelID
	a.windowMu.Lock()
	w, ok := a.contextWindows[key]
	a.windowMu.Unlock()
	if ok || a.store == nil {
		return w
	}
	// A window a provider stated before the app last started is kept in the store.
	w, err := a.store.ModelContextWindow(context.Background(), connectionID, modelID)
	if err != nil {
		logCause("context window", err)
		return 0
	}
	a.windowMu.Lock()
	defer a.windowMu.Unlock()
	if a.contextWindows == nil {
		a.contextWindows = make(map[string]int)
	}
	a.contextWindows[key] = w
	return w
}

// rememberContextWindow keeps the context window a provider stated, for later turns on the
// same connection and model, also after a restart.
func (a *API) rememberContextWindow(connectionID, modelID string, window int) {
	if window <= 0 {
		return
	}
	a.windowMu.Lock()
	if a.contextWindows == nil {
		a.contextWindows = make(map[string]int)
	}
	changed := a.contextWindows[connectionID+"\x00"+modelID] != window
	a.contextWindows[connectionID+"\x00"+modelID] = window
	a.windowMu.Unlock()
	if changed && a.store != nil {
		if err := a.store.SetModelContextWindow(context.Background(), connectionID, modelID, window, a.clock().UnixMilli()); err != nil {
			logCause("context window", err)
		}
	}
}

// compactionOf is how far a conversation's earlier turns are compacted, as its latest turn
// ended (turn.Final.Compaction, kept on the turn row), so its next turn starts from the same
// view, also after a restart.
// A turn that starts from a newer conversation context than that turn starts from none: it took
// the place of the turns the compaction left out.
func (a *API) compactionOf(convID string, contextVersion int) turn.CompactionState {
	if a.store == nil {
		return turn.CompactionState{}
	}
	raw, lastContext, err := a.store.LastTurnCompaction(context.Background(), convID)
	if err != nil {
		logCause("compaction", err)
		return turn.CompactionState{}
	}
	if lastContext != contextVersion {
		return turn.CompactionState{}
	}
	return decodeCompaction(raw)
}

// rememberTurnStart keeps the compaction, context window and conversation context version a turn starts
// with on its row, so a fork of the turn rebuilds the same view.
func (a *API) rememberTurnStart(turnID string, c turn.CompactionState, window, contextVersion int) {
	if a.store == nil {
		return
	}
	if err := a.store.SetTurnCompactionStart(context.Background(), turnID, encodeCompaction(c), window); err != nil {
		logCause("compaction", err)
	}
	if err := a.store.SetTurnContextVersion(context.Background(), turnID, contextVersion); err != nil {
		logCause("conversation context", err)
	}
}

// rememberCompaction keeps the compaction a turn ended with on its row.
func (a *API) rememberCompaction(turnID string, c turn.CompactionState) {
	if a.store == nil {
		return
	}
	if err := a.store.SetTurnCompactionEnd(context.Background(), turnID, encodeCompaction(c)); err != nil {
		logCause("compaction", err)
	}
}

func encodeCompaction(c turn.CompactionState) string {
	if c.IsZero() {
		return ""
	}
	b, _ := json.Marshal(c)
	return string(b)
}

func decodeCompaction(raw string) turn.CompactionState {
	var c turn.CompactionState
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			logCause("compaction", err)
			return turn.CompactionState{}
		}
	}
	return c
}

// localModelKey returns the loopback model server a base URL points at, as host:port, or
// "" for a hosted endpoint. A local server answers one request at a time whatever the
// model or preset, so every connection to it shares one key.
func localModelKey(canonicalBaseURL string) string {
	u, err := url.Parse(canonicalBaseURL)
	if err != nil {
		return ""
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.IsLoopback() {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[strings.ToLower(u.Scheme)]
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return ""
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(n)).String()
}

func classifyModelError(err error) (string, string) {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", "request timed out"
	}
	apiErr := mapModelAPIError(err)
	return apiErr.Code, apiErr.Message
}

// chatSink turns engine notices into chat.delta and chat.step notices.
type chatSink struct {
	a         *API
	convID    string
	turnID    string
	messageID int64
	reveal    *turnRevealer
}

func (s chatSink) Delta(text string) {
	if s.a.notifier == nil {
		return
	}
	text = s.reveal.delta(text)
	if text == "" {
		return
	}
	s.a.notifier.Notify(Notice{Kind: "chat.delta", Payload: ChatDeltaNotice{
		ConversationID: s.convID,
		TurnID:         s.turnID,
		MessageID:      s.messageID,
		Delta:          text,
	}})
}

func (s chatSink) Step(kind, label string) {
	if s.a.notifier == nil {
		return
	}
	s.a.notifier.Notify(Notice{Kind: "chat.step", Payload: ChatStepNotice{
		ConversationID: s.convID,
		TurnID:         s.turnID,
		Kind:           kind,
		Label:          label,
	}})
}

func (a *API) lookupDuplicateSend(ctx context.Context, convID, reqID string) (SendChatResponse, bool, error) {
	existingUser, err := a.store.FindMessageByRequestID(ctx, convID, reqID)
	if errors.Is(err, store.ErrNotFound) {
		return SendChatResponse{}, false, nil
	}
	if err != nil {
		return SendChatResponse{}, false, err
	}
	msgs, err := a.store.ListMessages(ctx, convID)
	if err != nil {
		return SendChatResponse{}, false, err
	}
	var assistantMsg store.Message
	found := false
	for _, m := range msgs {
		if m.TurnID == existingUser.TurnID && m.Role == store.RoleAssistant {
			assistantMsg = m
			found = true
			break
		}
	}
	if !found {
		// StartTurn writes both rows in one transaction, so a lone user row is corruption,
		// never a turn that is still starting. Do not report it as a successful send.
		return SendChatResponse{}, false, NewError("corrupt_history", "the earlier send of this message has no reply record")
	}
	// The stored reply holds handles; the screen shows it revealed, as GetConversation does.
	shown := a.revealMessages(ctx, convID, []store.Message{assistantMsg}, []MessageView{toMessageView(assistantMsg)})
	return SendChatResponse{
		ConversationID:   convID,
		TurnID:           existingUser.TurnID,
		UserMessage:      toMessageView(existingUser),
		AssistantMessage: shown[0],
		Deduplicated:     true,
	}, true, nil
}

// StopChat cancels an in-flight generation in conversationId (DA-09, DA-10).
func (a *API) StopChat(_ context.Context, req StopChatRequest) (StopChatResponse, error) {
	convID := strings.TrimSpace(req.ConversationID)
	if convID == "" {
		return StopChatResponse{}, NewError("invalid_params", "conversationId is required")
	}
	a.turnsMu.Lock()
	turn, ok := a.activeTurns[convID]
	a.turnsMu.Unlock()
	if !ok {
		return StopChatResponse{Stopped: false}, nil
	}
	turn.preempted.Store(true)
	turn.cancel()
	return StopChatResponse{Stopped: true}, nil
}

// stopAndWaitTurn stops the conversation's turn before its rows are deleted and waits for its
// end, which starts no follow-up on the conversation.
func (a *API) stopAndWaitTurn(convID string) {
	a.turnsMu.Lock()
	turn, ok := a.activeTurns[convID]
	a.turnsMu.Unlock()
	if !ok {
		return
	}
	turn.preempted.Store(true)
	turn.cancel()
	<-turn.done
}

func (a *API) resolveConversationModel(
	ctx context.Context,
	conv store.Conversation,
) (mc store.ModelConnection, baseURL string, apiKey []byte, fingerprint string, destLabel string, err error) {
	var targetID string
	isPinned := conv.DestinationFingerprint != ""
	if isPinned {
		if conv.OriginalConnectionID == "" {
			return store.ModelConnection{}, "", nil, "", "", NewError("conversation_read_only", "original model connection was removed; conversation is read-only")
		}
		targetID = conv.OriginalConnectionID
	} else {
		st, sErr := a.store.GetSettings(ctx)
		if sErr != nil {
			return store.ModelConnection{}, "", nil, "", "", sErr
		}
		if st.DefaultModelID == "" {
			return store.ModelConnection{}, "", nil, "", "", NewError("model_not_configured", "configure and activate a model connection before sending messages")
		}
		targetID = st.DefaultModelID
	}

	mc, err = a.store.GetModelConnection(ctx, targetID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if isPinned {
				return store.ModelConnection{}, "", nil, "", "", NewError("conversation_read_only", "original model connection was removed; conversation is read-only")
			}
			return store.ModelConnection{}, "", nil, "", "", NewError("model_not_configured", "default model connection not found")
		}
		return store.ModelConnection{}, "", nil, "", "", err
	}

	baseURL, apiKey, err = a.resolveConnectionSecrets(ctx, mc)
	if err != nil {
		return store.ModelConnection{}, "", nil, "", "", err
	}

	fp := computeDestinationFingerprint(mc.Adapter, baseURL, mc.ModelID)
	if isPinned && fp != conv.DestinationFingerprint {
		secrets.Wipe(apiKey)
		return store.ModelConnection{}, "", nil, "", "", NewError("conversation_read_only", "model endpoint or model ID changed since this conversation began; start a new conversation")
	}
	label := fmt.Sprintf("%s · %s", mc.SafeOrigin, mc.ModelID)
	return mc, baseURL, apiKey, fp, label, nil
}

func (a *API) loadConversationView(ctx context.Context, c store.Conversation) (ConversationView, error) {
	st, err := a.store.GetSettings(ctx)
	if err != nil {
		return ConversationView{}, err
	}
	models, err := a.store.ListModelConnections(ctx)
	if err != nil {
		return ConversationView{}, err
	}
	byID := make(map[string]store.ModelConnection, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}
	return a.buildConversationView(c, st.DefaultModelID, byID, func(mc store.ModelConnection) (string, error) {
		return a.resolveConnectionBaseURL(ctx, mc)
	}), nil
}

func (a *API) buildConversationView(
	c store.Conversation,
	defaultModelID string,
	modelsByID map[string]store.ModelConnection,
	resolveBase func(store.ModelConnection) (string, error),
) ConversationView {
	a.turnsMu.Lock()
	cur, active := a.activeTurns[c.ID]
	a.turnsMu.Unlock()

	view := ConversationView{
		Started:              c.DestinationFingerprint != "",
		ID:                   c.ID,
		Name:                 c.Name,
		OriginalConnectionID: c.OriginalConnectionID,
		DestinationLabel:     c.DestinationLabel,
		ActiveTurn:           active,
		FollowingUp:          active && cur.event,
		ExplainOnly:          c.ExplainOnly,
		CreatedAtMs:          c.CreatedAtMs,
		UpdatedAtMs:          c.UpdatedAtMs,
	}

	if c.DestinationFingerprint == "" {
		// Unbound conversation uses current default model.
		mc, ok := modelsByID[defaultModelID]
		if !ok {
			view.ReadOnly = true
			view.ReadOnlyReason = "Configure and activate a model connection to start chatting."
			return view
		}
		view.SafeOrigin = mc.SafeOrigin
		view.ModelID = mc.ModelID
		view.IsHosted = modelIsRemote(mc.ForwardsRemote, mc.SafeOrigin)
		view.DestinationLabel = fmt.Sprintf("%s · %s", mc.SafeOrigin, mc.ModelID)
		return view
	}

	// Bound conversation (DA-11).
	if c.OriginalConnectionID == "" {
		view.ReadOnly = true
		view.ReadOnlyReason = "Original model connection was removed. History is preserved read-only."
		view.IsHosted = isHostedOrigin(c.DestinationLabel)
		return view
	}
	mc, ok := modelsByID[c.OriginalConnectionID]
	if !ok {
		view.ReadOnly = true
		view.ReadOnlyReason = "Original model connection was removed. History is preserved read-only."
		view.IsHosted = isHostedOrigin(c.DestinationLabel)
		return view
	}

	baseURL, err := resolveBase(mc)
	if err != nil {
		view.ReadOnly = true
		view.ReadOnlyReason = "Unlock macOS Keychain to send messages to this destination."
		view.IsHosted = mc.ForwardsRemote || isHostedOrigin(c.DestinationLabel)
		return view
	}
	currentFP := computeDestinationFingerprint(mc.Adapter, baseURL, mc.ModelID)
	if currentFP != c.DestinationFingerprint {
		// Preserve historical pinned destination metadata; never display the newly edited destination on a frozen thread.
		view.ReadOnly = true
		view.ReadOnlyReason = "Model endpoint or model ID changed since this conversation started. Start a new conversation to use the updated destination."
		// The mark is fixed when the connection is added, so it still describes the pinned destination.
		view.IsHosted = mc.ForwardsRemote || isHostedOrigin(c.DestinationLabel)
		return view
	}

	view.SafeOrigin = mc.SafeOrigin
	view.ModelID = mc.ModelID
	view.IsHosted = modelIsRemote(mc.ForwardsRemote, mc.SafeOrigin)
	if view.DestinationLabel == "" {
		view.DestinationLabel = fmt.Sprintf("%s · %s", mc.SafeOrigin, mc.ModelID)
	}
	return view
}

func toMessageView(m store.Message) MessageView {
	return MessageView{
		ID:             m.ID,
		ConversationID: m.ConversationID,
		Seq:            m.Seq,
		Role:           string(m.Role),
		TurnID:         m.TurnID,
		Text:           m.Text,
		Status:         string(m.Status),
		CreatedAtMs:    m.CreatedAtMs,
		UpdatedAtMs:    m.UpdatedAtMs,
	}
}
