package openai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
)

const (
	maxToolArgBytes = 16 * 1024
	// maxStepCalls is a memory-safety ceiling on the calls an adapter keeps from one step,
	// clearly above every built-in profile's MaxCallsPerStep, which the turn enforces. Calls
	// past it are ignored, so a model never meets this limit in normal use.
	maxStepCalls = 16
	replyTool    = "reply"
	// finishLength is the Chat Completions finish_reason of a reply the output limit cut.
	finishLength = "length"

	// grammarFormatLine is the fixed last line of the grammar-wire system message.
	grammarFormatLine = `Answer with exactly one JSON object and nothing else: {"tool": "<name>", "args": {...}}. ` +
		`To answer in words or ask a question: {"tool": "reply", "args": {"text": "..."}}`
)

var replyParams = json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`)

type stepRequest struct {
	Model             string          `json:"model"`
	Messages          []wireMessage   `json:"messages"`
	Stream            bool            `json:"stream"`
	ResponseFormat    *responseFormat `json:"response_format,omitempty"`
	Tools             []wireTool      `json:"tools,omitempty"`
	ToolChoice        string          `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"`
	// MaxTokens is sent only when the profile sets an output cap: several providers refuse
	// max_tokens on newer models. OpenAI reasoning models take max_completion_tokens instead.
	MaxTokens           int      `json:"max_tokens,omitempty"`
	MaxCompletionTokens int      `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string   `json:"reasoning_effort,omitempty"`
	Temperature         *float64 `json:"temperature,omitempty"`
	TopP                *float64 `json:"top_p,omitempty"`
	// StreamOptions asks a streaming server for a last chunk with the usage.
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
	// PromptCacheKey routes OpenAI prompt caching by conversation.
	PromptCacheKey string `json:"prompt_cache_key,omitempty"`
	// CachePrompt asks llama-server to reuse the KV cache of the slot's last prompt.
	CachePrompt *bool `json:"cache_prompt,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// cacheOptions are the prompt-cache fields one preset accepts on the Chat Completions
// wire. A server that does not list a field never receives it, so an unknown field
// cannot fail a request.
type cacheOptions struct {
	// streamUsage sends stream_options.include_usage on a streaming request.
	streamUsage bool
	// cacheKey sends prompt_cache_key with the request's CacheKey.
	cacheKey bool
	// cachePrompt sends cache_prompt: true.
	cachePrompt bool
}

// cacheOptionsFor returns the prompt-cache fields of presetID. OpenAI caches a stable
// prefix on its own and routes by prompt_cache_key; llama-server reuses its slot's KV cache
// with cache_prompt; these presets, OpenRouter and Ollama report usage on a stream only when
// asked with stream_options.
func cacheOptionsFor(presetID string) cacheOptions {
	switch presetID {
	case "openai":
		return cacheOptions{streamUsage: true, cacheKey: true}
	case "llama-server":
		return cacheOptions{streamUsage: true, cachePrompt: true}
	case "openrouter", "ollama":
		return cacheOptions{streamUsage: true}
	}
	return cacheOptions{}
}

// isOpenAIReasoningModel reports whether modelID is a direct OpenAI reasoning-capable model
// (o1*, o3*, o4*, gpt-5* excluding gpt-5-chat*) that accepts reasoning_effort and
// max_completion_tokens on Chat Completions. Provider-prefixed IDs (e.g. OpenRouter's
// "openai/...") and local GGUF filenames return false so unsupported parameters are never sent.
func isOpenAIReasoningModel(modelID string) bool {
	m := strings.ToLower(strings.TrimSpace(modelID))
	if m == "" || strings.Contains(m, "/") || strings.HasSuffix(m, ".gguf") {
		return false
	}
	if strings.HasPrefix(m, "gpt-5-chat") {
		return false
	}
	for _, prefix := range []string{"o1", "o3", "o4", "gpt-5"} {
		if m == prefix || strings.HasPrefix(m, prefix+"-") || strings.HasPrefix(m, prefix+".") {
			return true
		}
	}
	return false
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type responseFormat struct {
	Type       string `json:"type"`
	JSONSchema struct {
		Name   string          `json:"name"`
		Schema json.RawMessage `json:"schema"`
	} `json:"json_schema"`
}

// variantSchema is one anyOf member of the grammar-wire response format.
type variantSchema struct {
	Type       string `json:"type"`
	Properties struct {
		Tool struct {
			Const string `json:"const"`
		} `json:"tool"`
		Args json.RawMessage `json:"args"`
	} `json:"properties"`
	Required             []string `json:"required"`
	AdditionalProperties bool     `json:"additionalProperties"`
}

// stepPlan is a built request plus what the response decoding needs.
type stepPlan struct {
	body []byte
	wire model.Wire
	// structured is set on the grammar wire with a non-empty catalog, where the content is
	// one JSON object.
	structured bool
}

// Step sends one model step and returns display text, tool calls, or both on the native
// wire. The profile picks the request shape (see buildStep), the output cap, the sampling
// and the retries of a request that failed before any reply byte (see poster). The
// Anthropic and Responses adapters always use the native wire. Cancellation returns
// Stopped and no error. Every returned call has a plain tool name and args that passed
// redactArgs; the turn checks the name and the args against the catalog. The JSON fallback
// wire returns at most one call. A JSON fallback object that fails the strict decode, or a
// call whose name is not a plain tool name, returns ErrMalformedOutput with no call and the
// display text already emitted. When the output limit cut the reply, the completed text and
// calls are kept and a cut call comes back with null args (see nativeCalls, grammarCutCall).
func (c *Client) Step(
	ctx context.Context,
	ep *egress.ModelEndpoint,
	presetID, canonicalBaseURL string,
	profile model.Profile,
	req model.Request,
	onText func(string),
	redactor *Redactor,
) (out model.Outcome, err error) {
	if ep == nil {
		return model.Outcome{}, errors.New("model: nil endpoint")
	}
	diag := &stepDiag{start: time.Now()}
	defer func() { diag.fill(&out.Diag) }()
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultGenTimeout)
		defer cancel()
	}
	p := poster{ep: ep, path: ResolveRoutes(presetID, canonicalBaseURL).ChatPath, backoff: profile.Retries.Backoff, sleep: c.sleep, diag: diag}
	if IsAnthropic(presetID, canonicalBaseURL) {
		return stepAnthropic(ctx, p, profile, req, onText, redactor)
	}
	if IsChatGPTPlan(presetID) {
		return stepResponses(ctx, p, profile, req, onText, redactor)
	}
	plan, err := buildStepWith(profile, cacheOptionsFor(presetID), req)
	if err != nil {
		return model.Outcome{}, err
	}
	maxOut := req.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = defaultMaxOutputBytes
	}
	if req.Stream {
		return stepStreaming(ctx, p, plan, maxOut, onText, redactor)
	}
	return stepNonStreaming(ctx, p, plan, maxOut, redactor)
}

// validateStepRequest checks the fields every wire needs: a model ID, a non-empty history,
// and catalog tools with unique names other than replyTool and valid object schemas.
// buildStep, buildAnthropicStep and buildResponsesStep share it.
func validateStepRequest(req model.Request) error {
	if strings.TrimSpace(req.ModelID) == "" {
		return errors.New("model: missing model id")
	}
	if len(req.History) == 0 {
		return errors.New("model: empty history")
	}
	inCatalog := make(map[string]bool, len(req.Catalog))
	for _, t := range req.Catalog {
		if t.Name == "" || t.Name == replyTool || inCatalog[t.Name] {
			return fmt.Errorf("model: invalid or repeated catalog tool name %q", t.Name)
		}
		inCatalog[t.Name] = true
		if err := model.CheckSchema(t.Params); err != nil {
			return fmt.Errorf("model: catalog tool %q: %w", t.Name, err)
		}
		var top struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(t.Params, &top); err != nil || top.Type != "object" {
			return fmt.Errorf("model: catalog tool %q: parameters must be an object schema", t.Name)
		}
	}
	return nil
}

// buildStep renders the request body for the profile's wire. The tool list is the whole
// catalog on every step of a turn, so the request prefix stays the same. The profile's
// output cap and sampling are sent only when set.
//
// JSON fallback: the system message is System, the catalog as text and grammarFormatLine, the
// same bytes on every step. A call in history is assistant text {"tool":..,"args":..} and
// a tool result is a user message "[tool result from NAME] RESULT". With a non-empty
// catalog, response_format is always sent: an anyOf of the reply variant and one variant
// per catalog tool, in catalog order. An empty catalog sends plain System and no
// response_format.
//
// Native: the system message is System alone. A non-empty catalog adds every tool with its
// schema, in catalog order, with tool_choice auto and parallel_tool_calls true. In history,
// an assistant message whose calls all fit the catalog uses tool_calls and its results tool
// messages; any other assistant message, and its results, use the JSON fallback wire's text
// form. The form depends only on the message and the catalog, so a message renders the same
// bytes on every request while the catalog stays the same.
func buildStep(profile model.Profile, req model.Request) (stepPlan, error) {
	return buildStepWith(profile, cacheOptions{}, req)
}

// buildStepWith is buildStep with the prompt-cache fields of opts. None of them changes
// from step to step of a conversation, so the prompt prefix stays the same.
func buildStepWith(profile model.Profile, opts cacheOptions, req model.Request) (stepPlan, error) {
	if err := validateStepRequest(req); err != nil {
		return stepPlan{}, err
	}

	grammar := profile.Wire == model.WireJSONFallback
	wire := model.WireNative
	if grammar {
		wire = model.WireJSONFallback
	}
	system := req.System
	if grammar {
		var err error
		if system, err = grammarSystem(req.System, req.Catalog); err != nil {
			return stepPlan{}, err
		}
	}
	msgs, err := historyMessages(grammar, req.Catalog, req.History)
	if err != nil {
		return stepPlan{}, err
	}
	if system != "" {
		msgs = append([]wireMessage{{Role: "system", Content: system}}, msgs...)
	}

	plan := stepPlan{wire: wire}
	body := stepRequest{
		Model:       req.ModelID,
		Messages:    msgs,
		Stream:      req.Stream,
		Temperature: profile.Sampling.Temperature,
		TopP:        profile.Sampling.TopP,
	}
	if isOpenAIReasoningModel(req.ModelID) {
		body.MaxCompletionTokens = profile.Tokens.MaxOutputTokens
		if profile.ReasoningEffort != "" {
			body.ReasoningEffort = profile.ReasoningEffort
		}
	} else {
		body.MaxTokens = profile.Tokens.MaxOutputTokens
	}
	switch {
	case grammar && len(req.Catalog) > 0:
		plan.structured = true
		reply, err := buildVariant(replyTool, replyParams)
		if err != nil {
			return stepPlan{}, err
		}
		anyOf := []json.RawMessage{reply}
		for _, t := range req.Catalog {
			v, err := buildVariant(t.Name, t.Params)
			if err != nil {
				return stepPlan{}, err
			}
			anyOf = append(anyOf, v)
		}
		schema, err := json.Marshal(struct {
			AnyOf []json.RawMessage `json:"anyOf"`
		}{anyOf})
		if err != nil {
			return stepPlan{}, err
		}
		body.ResponseFormat = &responseFormat{Type: "json_schema"}
		body.ResponseFormat.JSONSchema.Name = "step"
		body.ResponseFormat.JSONSchema.Schema = schema
	case !grammar && len(req.Catalog) > 0:
		for _, t := range req.Catalog {
			var wt wireTool
			wt.Type = "function"
			wt.Function.Name = t.Name
			wt.Function.Description = t.Description
			wt.Function.Parameters = t.Params
			body.Tools = append(body.Tools, wt)
		}
		parallel := true
		body.ToolChoice = "auto"
		body.ParallelToolCalls = &parallel
	}
	if opts.streamUsage && req.Stream {
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	if opts.cacheKey {
		body.PromptCacheKey = req.CacheKey
	}
	if opts.cachePrompt {
		on := true
		body.CachePrompt = &on
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		return stepPlan{}, fmt.Errorf("model: encode request: %w", err)
	}
	plan.body = bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return plan, nil
}

func grammarSystem(system string, catalog []model.Tool) (string, error) {
	if len(catalog) == 0 {
		return system, nil
	}
	var b strings.Builder
	if system != "" {
		b.WriteString(system)
		b.WriteString("\n\n")
	}
	b.WriteString("Tools:\n")
	for _, t := range catalog {
		var params bytes.Buffer
		if err := json.Compact(&params, t.Params); err != nil {
			return "", fmt.Errorf("model: catalog tool %q params are not JSON", t.Name)
		}
		fmt.Fprintf(&b, "%s: %s args schema: %s\n", t.Name, t.Description, params.Bytes())
	}
	b.WriteString(grammarFormatLine)
	return b.String(), nil
}

func buildVariant(name string, params json.RawMessage) (json.RawMessage, error) {
	var v variantSchema
	v.Type = "object"
	v.Properties.Tool.Const = name
	v.Properties.Args = params
	v.Required = []string{"tool", "args"}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("model: catalog tool %q schema is not JSON", name)
	}
	return out, nil
}

// catalogParams maps each catalog tool's name to its params schema, for callsFit.
func catalogParams(catalog []model.Tool) map[string]json.RawMessage {
	params := make(map[string]json.RawMessage, len(catalog))
	for _, t := range catalog {
		params[t.Name] = t.Params
	}
	return params
}

// callsFit reports whether every call names a catalog tool and has args its schema accepts.
// Every adapter replays a past assistant message natively only when its calls fit, because
// no provider is known to accept a past call to a tool missing from the request's tools.
// Any other message, and its results, use the text form (textFormCalls, textFormResult).
// The choice depends only on the message and the catalog, so a message renders the same
// bytes on every request while the catalog stays the same.
func callsFit(calls []model.Call, params map[string]json.RawMessage) bool {
	for _, call := range calls {
		schema, listed := params[call.Name]
		if !listed || model.ValidateArgs(schema, call.Args) != nil {
			return false
		}
	}
	return true
}

// textFormCalls renders an assistant message with calls as plain text: its text, then one
// {"tool":..,"args":..} object per line, with the args as the model wrote them.
func textFormCalls(text string, calls []model.Call) (string, error) {
	var lines []string
	if text != "" {
		lines = append(lines, text)
	}
	for _, call := range calls {
		obj, err := json.Marshal(struct {
			Tool string          `json:"tool"`
			Args json.RawMessage `json:"args"`
		}{call.Name, call.Args})
		if err != nil {
			return "", errors.New("model: history call args are not JSON")
		}
		lines = append(lines, string(obj))
	}
	return strings.Join(lines, "\n"), nil
}

// textFormResult renders the result of a text-form call as plain user text.
func textFormResult(name string, result json.RawMessage) string {
	return "[tool result from " + name + "] " + string(result)
}

// historyMessages renders history. An assistant message with calls is one wire message: on
// the native form its text and tool_calls, on the text form textFormCalls. allText renders
// every message in the text form; otherwise each assistant message with calls takes the
// native form when its calls fit the catalog (callsFit), and its results follow its form.
func historyMessages(allText bool, catalog []model.Tool, history []model.Message) ([]wireMessage, error) {
	params := catalogParams(catalog)
	callNames := make(map[string]string)
	textResult := make(map[string]bool)
	out := make([]wireMessage, 0, len(history))
	for i, m := range history {
		switch m.Role {
		case model.RoleUser:
			out = append(out, wireMessage{Role: "user", Content: m.Text})
		case model.RoleAssistant:
			if len(m.Calls) == 0 {
				out = append(out, wireMessage{Role: "assistant", Content: m.Text})
				continue
			}
			textTools := allText || !callsFit(m.Calls, params)
			var calls []wireToolCall
			for _, call := range m.Calls {
				if call.ID == "" || call.Name == "" {
					return nil, fmt.Errorf("model: history message %d has a call without an ID or name", i)
				}
				callNames[call.ID] = call.Name
				textResult[call.ID] = textTools
				var tc wireToolCall
				tc.ID = call.ID
				tc.Type = "function"
				tc.Function.Name = call.Name
				tc.Function.Arguments = string(call.Args)
				calls = append(calls, tc)
			}
			if textTools {
				text, err := textFormCalls(m.Text, m.Calls)
				if err != nil {
					return nil, fmt.Errorf("history message %d: %w", i, err)
				}
				out = append(out, wireMessage{Role: "assistant", Content: text})
				continue
			}
			out = append(out, wireMessage{Role: "assistant", Content: m.Text, ToolCalls: calls})
		case model.RoleTool:
			name, ok := callNames[m.CallID]
			if !ok {
				return nil, fmt.Errorf("model: history message %d answers an unknown call", i)
			}
			if textResult[m.CallID] {
				out = append(out, wireMessage{Role: "user", Content: textFormResult(name, m.Result)})
				continue
			}
			out = append(out, wireMessage{Role: "tool", Content: string(m.Result), ToolCallID: m.CallID})
		default:
			return nil, fmt.Errorf("model: history message %d has unknown role %q", i, m.Role)
		}
	}
	return out, nil
}

func stepStreaming(
	ctx context.Context,
	p poster,
	plan stepPlan,
	maxOut int,
	onText func(string),
	redactor *Redactor,
) (model.Outcome, error) {
	body, canceled, err := openStream(ctx, p, plan.body)
	if canceled {
		return model.Outcome{Streamed: true, Stopped: true}, nil
	}
	if err != nil {
		return model.Outcome{}, err
	}
	defer func() { _ = body.Close() }()

	sink := newTextSink(redactor, maxOut, onText)
	var (
		finish  string
		usage   model.Usage
		cached  *int
		calls   callAssembler
		raw     strings.Builder
		scanner replyScanner
	)
	// raw needs no cap of its own: readSSE bounds every byte read from the wire.
	structured := plan.structured
	stopped, err := readSSE(ctx, body, maxOut, func(payload string) error {
		p.diag.event()
		ch, rawUsage, err := decodeChunk(payload, &finish)
		if err != nil {
			return err
		}
		readUsage(rawUsage, &usage)
		readChatCachedTokens(rawUsage, &cached)
		if ch == nil {
			return nil
		}
		if err := calls.add(ch.Delta.ToolCalls); err != nil {
			return err
		}
		if ch.Delta.Content == nil || *ch.Delta.Content == "" {
			return nil
		}
		if !structured {
			return sink.write(*ch.Delta.Content)
		}
		raw.WriteString(*ch.Delta.Content)
		return sink.write(scanner.feed(*ch.Delta.Content))
	}, sink.flush)

	out := model.Outcome{Finish: finish, Streamed: true, Stopped: stopped, Interrupted: err != nil, Usage: usage}
	out.Diag.CachedTokens = cached
	if err != nil || stopped {
		out.Text = sink.full.String()
		return out, err
	}
	if plan.wire == model.WireJSONFallback && len(calls.slots) > 0 {
		out.Text = sink.full.String()
		return out, model.ErrMalformedOutput
	}
	truncated := finish == finishLength
	if structured {
		call, text, err := decodeGrammar(raw.String(), redactor)
		if errors.Is(err, model.ErrMalformedOutput) && truncated {
			if cut := grammarCutCall(raw.String(), redactor); cut != nil {
				call, err = cut, nil
			}
		}
		if err == nil && call == nil && !scanner.textStarted {
			if err = sink.write(text); err == nil {
				err = sink.flush()
			}
		}
		out.Text = sink.full.String()
		if call != nil {
			out.Calls = []model.Call{*call}
		}
		return out, err
	}
	out.Text = sink.full.String()
	if truncated {
		markLastCut(calls.slots)
	}
	out.Calls, err = nativeCalls(calls.slots, redactor)
	return out, err
}

func stepNonStreaming(
	ctx context.Context,
	p poster,
	plan stepPlan,
	maxOut int,
	redactor *Redactor,
) (model.Outcome, error) {
	resp, err := p.post(ctx, plan.body)
	if err != nil {
		if errors.Is(err, egress.ErrCanceled) || errors.Is(err, context.Canceled) {
			return model.Outcome{Stopped: true}, nil
		}
		return model.Outcome{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return model.Outcome{}, classifyHTTPError(resp.StatusCode, resp.Body)
	}
	var parsed struct {
		Error   json.RawMessage `json:"error"`
		Choices []struct {
			FinishReason string          `json:"finish_reason"`
			Error        json.RawMessage `json:"error"`
			Message      struct {
				Content   *string         `json:"content"`
				ToolCalls json.RawMessage `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return model.Outcome{}, ErrProviderError
	}
	if len(parsed.Error) > 0 && string(parsed.Error) != "null" {
		return model.Outcome{}, ErrProviderError
	}
	if len(parsed.Choices) == 0 {
		return model.Outcome{}, ErrProviderError
	}
	choice := parsed.Choices[0]
	if len(choice.Error) > 0 && string(choice.Error) != "null" {
		return model.Outcome{}, ErrProviderError
	}
	out := model.Outcome{Finish: choice.FinishReason}
	readUsage(parsed.Usage, &out.Usage)
	readChatCachedTokens(parsed.Usage, &out.Diag.CachedTokens)
	var content string
	if choice.Message.Content != nil {
		content = *choice.Message.Content
	}

	var calls []struct {
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if len(choice.Message.ToolCalls) > 0 && json.Unmarshal(choice.Message.ToolCalls, &calls) != nil {
		return model.Outcome{}, ErrProviderError
	}
	if plan.wire == model.WireJSONFallback && len(calls) > 0 {
		return out, model.ErrMalformedOutput
	}
	truncated := choice.FinishReason == finishLength

	var text string
	if plan.structured {
		call, decoded, err := decodeGrammar(content, redactor)
		if errors.Is(err, model.ErrMalformedOutput) && truncated {
			if cut := grammarCutCall(content, redactor); cut != nil {
				call, err = cut, nil
			}
		}
		if err != nil {
			return out, err
		}
		if call != nil {
			out.Calls = []model.Call{*call}
		}
		text = decoded
	} else {
		text = content
	}
	text = redactor.RedactString(stripLeakedToolXML(text))
	if len(text) > maxOut {
		return model.Outcome{}, ErrOutputTooLarge
	}
	out.Text = text

	if plan.wire != model.WireJSONFallback {
		calls = calls[:min(len(calls), maxStepCalls)]
		slots := make([]*callSlot, len(calls))
		for i, tc := range calls {
			if len(tc.Function.Arguments) > maxToolArgBytes {
				return model.Outcome{}, ErrOutputTooLarge
			}
			slots[i] = &callSlot{index: i, name: tc.Function.Name}
			slots[i].args.WriteString(tc.Function.Arguments)
		}
		if truncated {
			markLastCut(slots)
		}
		var err error
		out.Calls, err = nativeCalls(slots, redactor)
		return out, err
	}
	return out, nil
}

// decodeGrammar decodes one grammar-wire object strictly: exactly one JSON object with the
// keys tool and args once each. A reply needs args that match the reply schema, and returns
// its text. Any other tool name returns a call whose args passed redactArgs; the turn checks
// the name and the args against the catalog. It returns the reply text or the call, never both.
func decodeGrammar(raw string, redactor *Redactor) (*model.Call, string, error) {
	tool, args, ok := grammarEnvelope(raw)
	if !ok || tool == "" {
		return nil, "", model.ErrMalformedOutput
	}
	if tool == replyTool {
		if err := model.ValidateArgs(replyParams, args); err != nil {
			return nil, "", err
		}
		var obj struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(args, &obj); err != nil {
			return nil, "", model.ErrMalformedOutput
		}
		return nil, obj.Text, nil
	}
	if !plainToolName(tool, redactor) {
		return nil, "", model.ErrMalformedOutput
	}
	callArgs, err := redactCallArgs(args, redactor)
	if err != nil {
		return nil, "", err
	}
	return &model.Call{Name: tool, Args: callArgs}, "", nil
}

var toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// plainToolName reports whether a tool name from the model is safe to store and replay
// before the turn checks it against the catalog: a short identifier that the redactor
// leaves unchanged.
func plainToolName(name string, redactor *Redactor) bool {
	return toolNameRe.MatchString(name) && redactor.RedactString(name) == name
}

// grammarEnvelope reads one JSON object whose only keys are tool, a string, and args, any
// JSON value, each exactly once, with nothing after it.
func grammarEnvelope(raw string) (tool string, args json.RawMessage, ok bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", nil, false
	}
	seen := make(map[string]bool, 2)
	for dec.More() {
		tok, err := dec.Token()
		key, isKey := tok.(string)
		if err != nil || !isKey || seen[key] {
			return "", nil, false
		}
		seen[key] = true
		switch key {
		case "tool":
			err = dec.Decode(&tool)
		case "args":
			err = dec.Decode(&args)
		default:
			return "", nil, false
		}
		if err != nil {
			return "", nil, false
		}
	}
	if _, err := dec.Token(); err != nil {
		return "", nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", nil, false
	}
	return tool, args, seen["tool"] && seen["args"]
}

// grammarCutCall reads a JSON fallback object that the output limit cut. It returns a call
// when the object shows a complete plain tool name other than reply: with its args when
// they are complete, otherwise with null args. Any other cut object returns nil.
func grammarCutCall(raw string, redactor *Redactor) *model.Call {
	dec := json.NewDecoder(strings.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var tool string
	args := json.RawMessage("null")
	seen := make(map[string]bool, 2)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		key, isKey := tok.(string)
		// A closed object was not cut, so the strict decode's verdict stands.
		if !isKey || seen[key] {
			return nil
		}
		seen[key] = true
		var vErr error
		switch key {
		case "tool":
			vErr = dec.Decode(&tool)
		case "args":
			var a json.RawMessage
			if vErr = dec.Decode(&a); vErr == nil {
				args = a
			}
		default:
			return nil
		}
		if vErr != nil {
			break
		}
	}
	if tool == replyTool || !plainToolName(tool, redactor) {
		return nil
	}
	callArgs, err := redactCallArgs(args, redactor)
	if err != nil {
		return nil
	}
	return &model.Call{Name: tool, Args: callArgs}
}

// redactCallArgs runs redactArgs over a call's args, so a value is checked as it will be
// stored and replayed. Args that are not one JSON value come back as null, which no object
// schema accepts, so the turn answers invalid_arguments. The text is dropped because the
// redactor cannot decode the escapes of text that is not JSON.
func redactCallArgs(raw []byte, redactor *Redactor) (json.RawMessage, error) {
	args, ok := redactArgs(raw, redactor)
	if !ok {
		args = json.RawMessage("null")
	}
	if len(args) > maxToolArgBytes {
		return nil, ErrOutputTooLarge
	}
	return args, nil
}

// nativeCalls returns the calls of a native response in index order. A call whose name is
// not a plain tool name rejects the whole response, except a cut call, which is dropped:
// the output limit may have stopped it inside its name. Args that are not one complete JSON
// value, such as the args of a cut call, come back as null (redactCallArgs), so the turn
// answers the call with invalid_arguments and the partial text is never kept.
func nativeCalls(slots []*callSlot, redactor *Redactor) ([]model.Call, error) {
	if len(slots) == 0 {
		return nil, nil
	}
	ordered := slices.Clone(slots)
	slices.SortStableFunc(ordered, func(a, b *callSlot) int { return cmp.Compare(a.index, b.index) })
	out := make([]model.Call, 0, len(ordered))
	for _, slot := range ordered {
		if !plainToolName(slot.name, redactor) {
			if slot.cut {
				continue
			}
			return nil, model.ErrMalformedOutput
		}
		args, err := redactCallArgs([]byte(slot.args.String()), redactor)
		if err != nil {
			return nil, err
		}
		out = append(out, model.Call{Name: slot.name, Args: args})
	}
	return out, nil
}

// redactArgs runs the redactor over every string in one JSON value, keys included, after
// decoding escapes, so a secret written with \u escapes is caught. It re-encodes compactly
// and keeps key order, repeated keys and number literals, so a later ValidateArgs still sees
// them. ok is false when raw is not exactly one JSON value.
func redactArgs(raw []byte, redactor *Redactor) (out json.RawMessage, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var buf bytes.Buffer
	type frame struct {
		object bool
		n      int
	}
	var stack []frame
	done := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return buf.Bytes(), done
		}
		if err != nil || done {
			return nil, false
		}
		closing := tok == json.Delim('}') || tok == json.Delim(']')
		if n := len(stack); n > 0 && !closing {
			top := &stack[n-1]
			switch {
			case top.object && top.n%2 == 1:
				buf.WriteByte(':')
			case top.n > 0:
				buf.WriteByte(',')
			}
			top.n++
		}
		switch v := tok.(type) {
		case json.Delim:
			buf.WriteByte(byte(v))
			if closing {
				stack = stack[:len(stack)-1]
			} else {
				stack = append(stack, frame{object: v == '{'})
			}
		case string:
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(redactor.RedactString(v))
			buf.Truncate(buf.Len() - 1)
		case json.Number:
			buf.WriteString(string(v))
		case bool:
			buf.WriteString(strconv.FormatBool(v))
		case nil:
			buf.WriteString("null")
		}
		done = len(stack) == 0
	}
}

type callSlot struct {
	index int
	id    string
	name  string
	args  strings.Builder
	// cut marks the call that the output limit may have cut: the last one of a truncated
	// reply. Its args are never replaced with {}.
	cut bool
}

// markLastCut marks the last call in model order as cut.
func markLastCut(slots []*callSlot) {
	var last *callSlot
	for _, s := range slots {
		if last == nil || s.index > last.index {
			last = s
		}
	}
	if last != nil {
		last.cut = true
	}
}

// callAssembler joins streamed tool-call fragments by index. It keeps the first
// maxStepCalls calls, of at most maxToolArgBytes argument bytes each, and ignores the rest.
type callAssembler struct {
	slots []*callSlot
}

func (a *callAssembler) add(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var deltas []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &deltas); err != nil {
		return ErrProviderError
	}
	for _, d := range deltas {
		var slot *callSlot
		for _, s := range a.slots {
			if s.index == d.Index {
				slot = s
				break
			}
		}
		if slot == nil {
			if len(a.slots) == maxStepCalls {
				continue
			}
			slot = &callSlot{index: d.Index}
			a.slots = append(a.slots, slot)
		}
		// A different id or name on a known index means the provider mixed two calls.
		if !setOnce(&slot.id, d.ID) || !setOnce(&slot.name, d.Function.Name) {
			return ErrProviderError
		}
		if slot.args.Len()+len(d.Function.Arguments) > maxToolArgBytes {
			return ErrOutputTooLarge
		}
		slot.args.WriteString(d.Function.Arguments)
	}
	return nil
}

func setOnce(dst *string, v string) bool {
	if v == "" || *dst == v {
		return true
	}
	if *dst != "" {
		return false
	}
	*dst = v
	return true
}

func readUsage(raw json.RawMessage, u *model.Usage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var w struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	}
	if json.Unmarshal(raw, &w) == nil {
		u.PromptTokens, u.OutputTokens = w.PromptTokens, w.CompletionTokens
	}
}
