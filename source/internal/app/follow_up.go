package app

import (
	"context"
	"errors"
	"slices"
	"strings"

	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// Budgets of a follow-up turn (spec 11.5): one step that runs no tool after a confirmed
// transaction, and a small read-only budget to diagnose a reverted one.
const (
	confirmedFollowUpSteps = 1
	diagnoseSteps          = 4
	diagnoseToolCalls      = 4
)

var (
	errFollowUpQuestion    = NewError("question_open", "A question waits for your answer in this conversation. Answer or close it first.")
	errFollowUpUnavailable = NewError("follow_up_unavailable", "This event has no follow-up to start.")
)

// followUpBudget sets the policy data and the budgets of a follow-up turn from the events it
// claimed (followUpLimits). A follow-up keeps its own budgets after a web read.
func followUpBudget(t *turn.Turn, claimed []store.Event) {
	t.Diagnose, t.MaxModelSteps, t.MaxToolCalls = followUpLimits(claimed)
	t.WebMaxModelSteps, t.WebMaxToolCalls = 0, 0
}

// followUpBudgets are the budgets of followUpLimits, which the turn's diagnostics row records
// (store.NewTurnDiagnostics.Budgets), so the row and the running turn cannot differ.
func followUpBudgets(claimed []store.Event) (maxModelSteps, maxToolCalls int) {
	_, maxModelSteps, maxToolCalls = followUpLimits(claimed)
	return maxModelSteps, maxToolCalls
}

// followUpLimits are the policy data and the budgets of a follow-up turn that claimed the
// given events. Coalesced events take the reverted rules when any of them reverted.
// turn.Decide reads the distinction as plain data (Flags.Diagnose), never a tool name.
func followUpLimits(claimed []store.Event) (diagnose bool, maxModelSteps, maxToolCalls int) {
	if slices.ContainsFunc(claimed, func(e store.Event) bool { return e.Kind == store.EventReverted }) {
		return true, diagnoseSteps, diagnoseToolCalls
	}
	return false, confirmedFollowUpSteps, 0
}

// followUpStart decides, under the turn slot, that a follow-up turn may start: never while a
// question waits for the user, since a turn's start would close the question.
func (a *API) followUpStart(ctx context.Context, convID string) (questionStart, error) {
	_, err := a.store.OpenQuestion(ctx, convID)
	switch {
	case err == nil:
		return questionStart{}, errFollowUpQuestion
	case !errors.Is(err, store.ErrNotFound):
		return questionStart{}, err
	}
	return questionStart{kind: turn.TurnEvent}, nil
}

// kickFollowUp starts, in the background, the follow-up turn of a conversation's pending
// follow-ups. It waits behind a running turn of the conversation, whose end kicks again, and
// every follow-up pending when the turn starts joins it. The worker belongs to the payment
// background, so ShutdownAPI joins it before SQLite closes.
func (a *API) kickFollowUp(convID string) { a.kickFollowUpAfter(convID, nil) }

// kickFollowUpAfter is kickFollowUp once ended closes; nil starts at once.
func (a *API) kickFollowUpAfter(convID string, ended <-chan struct{}) {
	p := a.paymentWork
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx.Err() != nil {
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		if ended != nil {
			select {
			case <-ended:
			case <-p.ctx.Done():
				return
			}
		}
		a.runFollowUp(p.ctx, convID)
	}()
}

func (a *API) runFollowUp(ctx context.Context, convID string) {
	a.turnsMu.Lock()
	_, busy := a.activeTurns[convID]
	a.turnsMu.Unlock()
	if busy {
		return
	}
	if pending, err := a.store.HasPendingFollowUp(ctx, convID); err != nil || !pending {
		return
	}
	_, err := a.startTurn(ctx, turnInput{convID: convID, followUp: &followUpInput{}})
	var apiErr *APIError
	if err != nil && (!errors.As(err, &apiErr) || apiErr.Code != "turn_in_progress") {
		logCause("follow-up", err)
	}
}

// TriggerEventFollowUp starts the follow-up turn of one settlement event at the user's
// request: Diagnose after a reverted transaction, Follow up after a confirmed one. It refuses
// with a closed code an event that is not a settlement or already had its follow-up
// (follow_up_unavailable), a conversation with a running turn (turn_in_progress), an open
// question (question_open) and a read-only conversation (conversation_read_only).
func (a *API) TriggerEventFollowUp(ctx context.Context, req TriggerEventFollowUpRequest) (TriggerEventFollowUpResponse, error) {
	if err := a.requireStore(); err != nil {
		return TriggerEventFollowUpResponse{}, err
	}
	convID := strings.TrimSpace(req.ConversationID)
	eventID := strings.TrimSpace(req.EventID)
	if convID == "" || eventID == "" || len(eventID) > 128 {
		return TriggerEventFollowUpResponse{}, NewError("invalid_params", "conversationId and eventId are required")
	}
	e, err := a.store.GetEvent(ctx, convID, eventID)
	if errors.Is(err, store.ErrNotFound) {
		return TriggerEventFollowUpResponse{}, NewError("not_found", "event not found")
	}
	if err != nil {
		return TriggerEventFollowUpResponse{}, err
	}
	if !e.FollowUpAllowed() {
		return TriggerEventFollowUpResponse{}, errFollowUpUnavailable
	}
	res, err := a.startTurn(ctx, turnInput{convID: convID, followUp: &followUpInput{eventID: eventID}})
	if err != nil {
		return TriggerEventFollowUpResponse{}, err
	}
	return TriggerEventFollowUpResponse{
		ConversationID:   res.ConversationID,
		TurnID:           res.TurnID,
		UserMessage:      res.UserMessage,
		AssistantMessage: res.AssistantMessage,
	}, nil
}
