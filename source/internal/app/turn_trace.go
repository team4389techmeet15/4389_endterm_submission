package app

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/turntrace"
)

// GetTurnTraceRequest names one chat turn.
type GetTurnTraceRequest struct {
	TurnID string `json:"turnId"`
}

// TurnTraceResponse is the trace of one turn for the Trace tab of the Record view
// (docs/design/observability-replay.md, Section 6). The trace holds structural data and
// what the model received for the user message. It holds no tool argument, no tool result,
// no step text and not the message as the user typed it.
type TurnTraceResponse struct {
	Trace turntrace.TurnTrace `json:"trace"`
	// PolicyLines holds the fixed sentences of each tool step with a stored policy trace,
	// keyed by the step number.
	PolicyLines map[string][]string `json:"policyLines"`
}

// GetTurnTrace returns the trace of one turn. It reads stored rows only and changes nothing.
func (a *API) GetTurnTrace(ctx context.Context, req GetTurnTraceRequest) (TurnTraceResponse, error) {
	if err := a.requireStore(); err != nil {
		return TurnTraceResponse{}, err
	}
	id := strings.TrimSpace(req.TurnID)
	if !core.ValidScope(id) {
		return TurnTraceResponse{}, NewError("invalid_params", "turnId must be the id of a turn")
	}
	rows, err := turntrace.Load(ctx, a.store, id)
	if errors.Is(err, store.ErrNotFound) {
		return TurnTraceResponse{}, NewError("not_found", "No turn is recorded under this id.")
	}
	if err != nil {
		// A read error is reported without its text, which can name stored values.
		return TurnTraceResponse{}, NewError("trace_read_failed", "The trace could not be read.")
	}
	trace := turntrace.Build(rows, turntrace.Options{Content: turntrace.UserMessage})
	lines := map[string][]string{}
	for _, s := range trace.Steps {
		if s.ToolStep != nil && s.ToolStep.Policy != nil {
			lines[strconv.Itoa(s.N)] = turntrace.PolicyLines(*s.ToolStep.Policy)
		}
	}
	return TurnTraceResponse{Trace: trace, PolicyLines: lines}, nil
}
