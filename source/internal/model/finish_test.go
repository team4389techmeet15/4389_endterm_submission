package model

import "testing"

// The finish strings of each wire are external facts, checked on 2026-11-29:
//   - Chat Completions finish_reason: stop, length, tool_calls, content_filter and the
//     deprecated function_call (https://developers.openai.com/api/reference/resources/chat).
//   - Messages API stop_reason: end_turn, max_tokens, stop_sequence, tool_use, pause_turn,
//     refusal, model_context_window_exceeded
//     (https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons).
//   - Responses: the adapter sets "stop" for response.completed and "max_output_tokens" for
//     an incomplete response with that reason (internal/model/openai/responses.go).
func TestFinishClassMapsEveryWireToTheClosedSet(t *testing.T) {
	for finish, want := range map[string]string{
		"":                              "",
		"stop":                          FinishStop,
		"end_turn":                      FinishStop,
		"stop_sequence":                 FinishStop,
		"length":                        FinishLength,
		"max_tokens":                    FinishLength,
		"max_output_tokens":             FinishLength,
		"model_context_window_exceeded": FinishLength,
		"tool_calls":                    FinishToolCalls,
		"function_call":                 FinishToolCalls,
		"tool_use":                      FinishToolCalls,
		"content_filter":                FinishContentFilter,
		"refusal":                       FinishContentFilter,
		"pause_turn":                    FinishOther,
		"error":                         FinishOther,
		"STOP":                          FinishOther,
		" stop":                         FinishOther,
		"sk-canary-0123456789abcdef":    FinishOther,
	} {
		if got := FinishClass(finish); got != want {
			t.Errorf("FinishClass(%q) = %q, want %q", finish, got, want)
		}
	}
}
