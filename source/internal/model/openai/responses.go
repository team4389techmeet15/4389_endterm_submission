package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
)

// ChatGPT plan usage through "Sign in with ChatGPT" runs on the OpenAI Responses API
// (developers.openai.com/siwc/token-sharing-open-source/models-and-inference, checked
// 2026-11-26). That flow requires store:false and stream:true on every request, rejects
// explicit system message items, and does not accept temperature, top_p or metadata, so a
// profile's sampling is never sent on this route.

// ChatGPTPresetID is the preset for a ChatGPT plan connection.
const ChatGPTPresetID = "chatgpt"

// IsChatGPTPlan reports whether presetID is a ChatGPT plan connection.
func IsChatGPTPlan(presetID string) bool {
	return strings.EqualFold(strings.TrimSpace(presetID), ChatGPTPresetID)
}

type responsesRequest struct {
	Model             string              `json:"model"`
	Instructions      string              `json:"instructions,omitempty"`
	Input             []json.RawMessage   `json:"input"`
	Tools             []responsesTool     `json:"tools,omitempty"`
	ToolChoice        string              `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool               `json:"parallel_tool_calls,omitempty"`
	MaxOutputTokens   int                 `json:"max_output_tokens,omitempty"`
	Reasoning         *responsesReasoning `json:"reasoning,omitempty"`
	Store             bool                `json:"store"`
	Stream            bool                `json:"stream"`
}

type responsesReasoning struct {
	Effort string `json:"effort"`
}

// isResponsesReasoningModel reports whether modelID accepts the Responses API reasoning
// object (o1*, o3*, o4*, gpt-5*, codex*). Non-reasoning models return false so the field
// is omitted and never triggers a 400 error.
func isResponsesReasoningModel(modelID string) bool {
	if isOpenAIReasoningModel(modelID) {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(modelID))
	if m == "" || strings.Contains(m, "/") || strings.HasSuffix(m, ".gguf") {
		return false
	}
	return m == "codex" || strings.HasPrefix(m, "codex-") || strings.HasPrefix(m, "codex.")
}

type responsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	// Strict stays false: OpenAI strict mode needs every property required, which
	// Verity's optional fields do not meet. Verity validates every call itself.
	Strict bool `json:"strict"`
}

// responsesOutputItem is one item of a completed response's output array.
type responsesOutputItem struct {
	Type    string `json:"type"`
	CallID  string `json:"call_id"`
	Name    string `json:"name"`
	Args    string `json:"arguments"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

func buildResponsesStep(profile model.Profile, req model.Request) (stepPlan, []byte, error) {
	if err := validateStepRequest(req); err != nil {
		return stepPlan{}, nil, err
	}
	input, err := responsesInput(req.Catalog, req.History)
	if err != nil {
		return stepPlan{}, nil, err
	}
	plan := stepPlan{wire: model.WireNative}
	body := responsesRequest{
		Model:           req.ModelID,
		Instructions:    req.System,
		Input:           input,
		MaxOutputTokens: profile.Tokens.MaxOutputTokens,
		Store:           false,
		Stream:          true,
	}
	if profile.ReasoningEffort != "" && isResponsesReasoningModel(req.ModelID) {
		body.Reasoning = &responsesReasoning{Effort: profile.ReasoningEffort}
	}
	for _, t := range req.Catalog {
		body.Tools = append(body.Tools, responsesTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: t.Params})
	}
	if len(body.Tools) > 0 {
		parallel := true
		body.ToolChoice = "auto"
		body.ParallelToolCalls = &parallel
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		return stepPlan{}, nil, fmt.Errorf("model: encode request: %w", err)
	}
	return plan, bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// responsesInput converts history to Responses input items. A step whose calls fit the
// catalog (callsFit) sends each call as a function_call item without an item id, so no
// stored reasoning item is required, and each result as a function_call_output item. Any
// other step sends its calls as assistant text and its results as user text, in the text
// form.
func responsesInput(catalog []model.Tool, history []model.Message) ([]json.RawMessage, error) {
	params := catalogParams(catalog)
	textCalls := make(map[string]string)
	var out []json.RawMessage
	add := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		out = append(out, b)
		return nil
	}
	for _, m := range history {
		var err error
		switch m.Role {
		case model.RoleUser:
			if strings.TrimSpace(m.Text) != "" {
				err = add(map[string]string{"role": "user", "content": m.Text})
			}
		case model.RoleAssistant:
			if len(m.Calls) > 0 && !callsFit(m.Calls, params) {
				var text string
				if text, err = textFormCalls(m.Text, m.Calls); err == nil {
					err = add(map[string]string{"role": "assistant", "content": text})
				}
				for _, call := range m.Calls {
					textCalls[call.ID] = call.Name
				}
				break
			}
			if strings.TrimSpace(m.Text) != "" {
				err = add(map[string]string{"role": "assistant", "content": m.Text})
			}
			for _, call := range m.Calls {
				if err != nil {
					break
				}
				err = add(map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": string(call.Args)})
			}
		case model.RoleTool:
			if name, ok := textCalls[m.CallID]; ok {
				err = add(map[string]string{"role": "user", "content": textFormResult(name, m.Result)})
				break
			}
			err = add(map[string]string{"type": "function_call_output", "call_id": m.CallID, "output": string(m.Result)})
		default:
			return nil, fmt.Errorf("model: unknown role %q", m.Role)
		}
		if err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, errors.New("model: empty history")
	}
	return out, nil
}

func stepResponses(
	ctx context.Context,
	p poster,
	profile model.Profile,
	req model.Request,
	onText func(string),
	redactor *Redactor,
) (model.Outcome, error) {
	_, body, err := buildResponsesStep(profile, req)
	if err != nil {
		return model.Outcome{}, err
	}
	maxOut := req.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = defaultMaxOutputBytes
	}
	// The wire always streams in this flow; live text reaches the UI only when the
	// connection has streaming turned on.
	if !req.Stream {
		onText = nil
	}
	stream, err := p.stream(ctx, body, "text/event-stream")
	if err != nil {
		if errors.Is(err, egress.ErrCanceled) || errors.Is(err, context.Canceled) {
			return model.Outcome{Stopped: true}, nil
		}
		return model.Outcome{}, err
	}
	defer func() { _ = stream.Body.Close() }()
	if stream.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(stream.Body, 16*1024))
		return model.Outcome{}, classifyHTTPError(stream.StatusCode, errBody)
	}

	out := model.Outcome{Streamed: req.Stream}
	sink := newTextSink(redactor, maxOut, onText)
	sawDelta := false
	var final []responsesOutputItem
	done := false
	// truncated marks a reply the max_output_tokens limit cut. Its output is kept like a
	// completed one, except that a cut last call never gets {} args.
	truncated := false

	processEvent := func(data []byte) error {
		if len(bytes.TrimSpace(data)) == 0 {
			return nil
		}
		p.diag.event()
		var ev struct {
			Type     string `json:"type"`
			Delta    string `json:"delta"`
			Response struct {
				Status string                `json:"status"`
				Output []responsesOutputItem `json:"output"`
				Usage  struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
				IncompleteDetails struct {
					Reason string `json:"reason"`
				} `json:"incomplete_details"`
				Error providerErrorObject `json:"error"`
			} `json:"response"`
			// An "error" event carries the fields at the top level or under "error".
			Code  json.RawMessage     `json:"code"`
			Param string              `json:"param"`
			Error providerErrorObject `json:"error"`
		}
		if err := json.Unmarshal(data, &ev); err != nil {
			return ErrProviderError
		}
		switch ev.Type {
		case "response.output_text.delta":
			if ev.Delta != "" {
				sawDelta = true
				return sink.write(ev.Delta)
			}
		case "response.completed":
			final = ev.Response.Output
			out.Usage.PromptTokens = ev.Response.Usage.InputTokens
			out.Usage.OutputTokens = ev.Response.Usage.OutputTokens
			out.Diag.CachedTokens = responsesCachedTokens(data)
			out.Finish = "stop"
			done = true
		case "response.incomplete":
			if ev.Response.IncompleteDetails.Reason == "max_output_tokens" {
				final = ev.Response.Output
				out.Usage.PromptTokens = ev.Response.Usage.InputTokens
				out.Usage.OutputTokens = ev.Response.Usage.OutputTokens
				out.Diag.CachedTokens = responsesCachedTokens(data)
				out.Finish = "max_output_tokens"
				truncated, done = true, true
				return nil
			}
			out.Interrupted = true
			return ErrIncompleteStream
		case "response.failed":
			// Usage-limit failures such as subscription_sharing_usage_limit_exceeded
			// arrive here mid-stream, and so can a prompt too long for the context window.
			err := withProviderDetail(ErrMidStreamError, ev.Response.Error)
			if ctxErr, ok := contextLengthError(ev.Response.Error, err); ok {
				return ctxErr
			}
			return err
		case "error":
			obj := ev.Error
			if obj.code() == "" {
				obj = providerErrorObject{Code: ev.Code, Param: ev.Param}
			}
			err := withProviderDetail(ErrMidStreamError, obj)
			if ctxErr, ok := contextLengthError(obj, err); ok {
				return ctxErr
			}
			return err
		}
		return nil
	}

	rawLimit := maxOut * 8
	if rawLimit < minMaxRawWireBytes {
		rawLimit = minMaxRawWireBytes
	}
	reader := bufio.NewReaderSize(io.LimitReader(stream.Body, int64(rawLimit)+1), 32*1024)
	var rawRead int
	var eventBuf bytes.Buffer
	fail := func(e error) (model.Outcome, error) {
		out.Text = sink.full.String()
		return out, e
	}
	for !done {
		line, rErr := reader.ReadString('\n')
		rawRead += len(line)
		if rawRead > rawLimit || len(line) > maxSSELineBytes {
			return fail(ErrOutputTooLarge)
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if eventBuf.Len() > 0 {
				if pErr := processEvent(eventBuf.Bytes()); pErr != nil {
					return fail(pErr)
				}
				eventBuf.Reset()
			}
		} else if strings.HasPrefix(trimmed, "data:") {
			payload := strings.TrimPrefix(strings.TrimPrefix(trimmed, "data:"), " ")
			if eventBuf.Len()+len(payload) > maxSSEEventBytes {
				return fail(ErrOutputTooLarge)
			}
			if eventBuf.Len() > 0 {
				eventBuf.WriteByte('\n')
			}
			eventBuf.WriteString(payload)
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			if errors.Is(rErr, egress.ErrCanceled) || errors.Is(rErr, context.Canceled) {
				out.Stopped = true
				out.Text = sink.full.String()
				return out, nil
			}
			return fail(rErr)
		}
	}
	if !done && eventBuf.Len() > 0 {
		if pErr := processEvent(eventBuf.Bytes()); pErr != nil {
			return fail(pErr)
		}
	}
	if !done {
		out.Interrupted = true
		if err := sink.flush(); err != nil {
			return fail(err)
		}
		return fail(ErrIncompleteStream)
	}

	// The completed response is authoritative for text when no deltas arrived, and
	// always for function calls.
	var slots []*callSlot
	for i, item := range final {
		switch item.Type {
		case "message":
			if sawDelta {
				continue
			}
			for _, c := range item.Content {
				if c.Type == "output_text" && c.Text != "" {
					if err := sink.write(c.Text); err != nil {
						return fail(err)
					}
				}
			}
		case "function_call":
			if len(slots) >= maxStepCalls {
				continue
			}
			if len(item.Args) > maxToolArgBytes {
				return fail(ErrOutputTooLarge)
			}
			s := &callSlot{index: i, id: item.CallID, name: item.Name}
			// The last item of a cut reply is the one the limit stopped.
			s.cut = truncated && i == len(final)-1
			if strings.TrimSpace(item.Args) == "" && !s.cut {
				s.args.WriteString("{}")
			} else {
				s.args.WriteString(item.Args)
			}
			slots = append(slots, s)
		}
	}
	if err := sink.flush(); err != nil {
		return fail(err)
	}
	out.Text = sink.full.String()
	out.Calls, err = nativeCalls(slots, redactor)
	if err == nil && truncated && strings.TrimSpace(out.Text) == "" && len(out.Calls) == 0 {
		// The limit left nothing usable.
		out.Interrupted = true
		return out, ErrOutputTooLarge
	}
	return out, err
}

// providerErrorObject is an OpenAI-style error object. Only its machine-readable code,
// type and parameter name are kept; the free-text message is dropped because it can
// echo request content.
type providerErrorObject struct {
	Code  json.RawMessage `json:"code"`
	Type  string          `json:"type"`
	Param string          `json:"param"`
	// Message is read only to recognise a context-length error and its numbers. It is
	// never kept, logged or shown, because a provider message can quote the prompt.
	Message string `json:"message"`
	// NCtx and NPromptTokens are llama-server's numbers on exceed_context_size_error.
	NCtx          int `json:"n_ctx"`
	NPromptTokens int `json:"n_prompt_tokens"`
}

func (o providerErrorObject) code() string {
	var c string
	if json.Unmarshal(o.Code, &c) == nil && c != "" {
		return c
	}
	return o.Type
}

// ProviderDetailError adds the provider's error code and parameter name to a model
// error sentinel, so the person can see why a request failed. Both values pass
// safeProviderToken, so no free text, key or message content reaches the UI.
type ProviderDetailError struct {
	Err   error
	Code  string
	Param string
}

func (e *ProviderDetailError) Error() string { return e.Err.Error() + " (" + e.Code + ")" }
func (e *ProviderDetailError) Unwrap() error { return e.Err }

// ProviderDetail returns the provider's error code and parameter name, if err carries them.
func ProviderDetail(err error) (code, param string) {
	var d *ProviderDetailError
	if errors.As(err, &d) {
		return d.Code, d.Param
	}
	return "", ""
}

func withProviderDetail(base error, obj providerErrorObject) error {
	code := safeProviderToken(obj.code())
	if code == "" {
		return base
	}
	return &ProviderDetailError{Err: base, Code: code, Param: safeProviderToken(obj.Param)}
}

// safeProviderToken keeps an identifier-like value (letters, digits, _ . - [ ]) of at
// most 64 bytes and returns "" for anything else.
func safeProviderToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, r := range s {
		ok := r == '_' || r == '.' || r == '-' || r == '[' || r == ']' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !ok {
			return ""
		}
	}
	return s
}
