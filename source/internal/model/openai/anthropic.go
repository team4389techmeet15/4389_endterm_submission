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
	"strconv"
	"strings"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
)

const (
	// defaultAnthropicMaxTokens is the max_tokens value sent when the profile sets no output
	// cap. The Messages API requires the field. A reply or tool call that reaches it ends
	// with stop_reason anthropicStopMaxTokens.
	defaultAnthropicMaxTokens = 4096
	anthropicStopMaxTokens    = "max_tokens"
)

type anthropicRequest struct {
	Model     string `json:"model"`
	MaxTokens int    `json:"max_tokens"`
	// System is a list of text blocks, so the system prompt can carry a cache breakpoint.
	System       []anthropicBlock       `json:"system,omitempty"`
	Messages     []anthropicMessage     `json:"messages"`
	Tools        []anthropicTool        `json:"tools,omitempty"`
	Stream       bool                   `json:"stream"`
	Temperature  *float64               `json:"temperature,omitempty"`
	TopP         *float64               `json:"top_p,omitempty"`
	OutputConfig *anthropicOutputConfig `json:"output_config,omitempty"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort"`
}

// anthropicSupportsEffort reports whether modelID supports Anthropic's stable
// output_config.effort parameter without a beta header (Claude 4.6 and Claude 5+).
// Older models (Claude 3.x, 4.0, 4.5) return false so no unsupported field is sent.
func anthropicSupportsEffort(modelID string) bool {
	m := strings.ToLower(strings.TrimSpace(modelID))
	if !strings.HasPrefix(m, "claude-") || strings.Contains(m, "/") {
		return false
	}
	rest := strings.TrimPrefix(m, "claude-")
	for _, family := range []string{"opus-", "sonnet-", "haiku-"} {
		if strings.HasPrefix(rest, family) {
			rest = strings.TrimPrefix(rest, family)
			break
		}
	}
	parts := strings.FieldsFunc(rest, func(r rune) bool { return r == '-' || r == '.' })
	if len(parts) == 0 {
		return false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	if major >= 5 {
		return true
	}
	if major == 4 && len(parts) >= 2 {
		minor, err := strconv.Atoi(parts[1])
		return err == nil && minor >= 6 && minor < 100
	}
	return false
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	// CacheControl marks the block as the end of a cached prefix.
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

// anthropicCacheControl marks the end of a prompt prefix that Anthropic caches (prompt
// caching, "ephemeral" with the default 5-minute lifetime).
type anthropicCacheControl struct {
	Type string `json:"type"`
}

// ephemeral is the one cache_control value Verity sends.
func ephemeral() *anthropicCacheControl { return &anthropicCacheControl{Type: "ephemeral"} }

// blockRef names one block of a Messages API turn list.
type blockRef struct{ msg, block int }

// anthropicBlocks returns the block list of one turn.
func anthropicBlocks(m anthropicMessage) []anthropicBlock {
	blocks, _ := m.Content.([]anthropicBlock)
	return blocks
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
	// Strict asks the API to guarantee the arguments match InputSchema.
	Strict bool `json:"strict,omitempty"`
	// CacheControl on the last tool caches the whole tool list.
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

// anthropicStrictUnsupported lists schema keywords Verity's subset uses that Anthropic's
// strict tool use does not accept. Anthropic's structured-output limits reject string/array
// length and numeric bounds in strict schemas. The turn still validates every call against
// the full schema, so these limits hold.
var anthropicStrictUnsupported = []string{
	"minLength", "maxLength", "pattern",
	"minItems", "maxItems",
	"minimum", "maximum",
}

// Anthropic's strict tool grammar engine caps requests at 20 strict tools and 24 optional
// parameters across strict schemas; larger catalogs fall back to non-strict wire schemas
// while Go's turn engine still validates every tool call strictly against the full schema.
const (
	anthropicMaxStrictTools          = 20
	anthropicMaxStrictOptionalParams = 24
)

func anthropicCanUseStrict(catalog []model.Tool) bool {
	if len(catalog) == 0 || len(catalog) > anthropicMaxStrictTools {
		return false
	}
	optional := 0
	var countOptional func(n any)
	countOptional = func(n any) {
		m, ok := n.(map[string]any)
		if !ok {
			if arr, ok := n.([]any); ok {
				for _, item := range arr {
					countOptional(item)
				}
			}
			return
		}
		if props, ok := m["properties"].(map[string]any); ok {
			req := make(map[string]bool)
			if reqList, ok := m["required"].([]any); ok {
				for _, r := range reqList {
					if name, ok := r.(string); ok {
						req[name] = true
					}
				}
			}
			for name, child := range props {
				if !req[name] {
					optional++
				}
				countOptional(child)
			}
		}
		for k, child := range m {
			if k == "properties" {
				continue
			}
			countOptional(child)
		}
	}
	for _, t := range catalog {
		var v any
		if err := json.Unmarshal(t.Params, &v); err != nil {
			return false
		}
		countOptional(v)
		if optional > anthropicMaxStrictOptionalParams {
			return false
		}
	}
	return true
}

// strictToolSchema returns schema with anthropicStrictUnsupported keywords removed at
// every level, for use with strict tool use.
func strictToolSchema(schema json.RawMessage) (json.RawMessage, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(schema))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("model: tool schema is not JSON: %w", err)
	}
	// keywords is false for a "properties" map, whose keys are argument names, so an
	// argument that happens to be named "pattern" is kept.
	var strip func(n any, keywords bool)
	strip = func(n any, keywords bool) {
		switch t := n.(type) {
		case map[string]any:
			if keywords {
				for _, k := range anthropicStrictUnsupported {
					delete(t, k)
				}
			}
			for k, child := range t {
				strip(child, !keywords || k != "properties")
			}
		case []any:
			for _, child := range t {
				strip(child, true)
			}
		}
	}
	strip(v, true)
	return json.Marshal(v)
}

func stepAnthropic(
	ctx context.Context,
	p poster,
	profile model.Profile,
	req model.Request,
	onText func(string),
	redactor *Redactor,
) (model.Outcome, error) {
	plan, body, err := buildAnthropicStep(profile, req)
	if err != nil {
		return model.Outcome{}, err
	}
	plan.body = body
	maxOut := req.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = defaultMaxOutputBytes
	}
	if req.Stream {
		return stepAnthropicStreaming(ctx, p, plan, maxOut, onText, redactor)
	}
	return stepAnthropicNonStreaming(ctx, p, plan, maxOut, redactor)
}

func buildAnthropicStep(profile model.Profile, req model.Request) (stepPlan, []byte, error) {
	if err := validateStepRequest(req); err != nil {
		return stepPlan{}, nil, err
	}

	msgs, at, err := anthropicHistoryBlocks(req.Catalog, req.History)
	if err != nil {
		return stepPlan{}, nil, err
	}

	plan := stepPlan{wire: model.WireNative}
	useStrict := anthropicCanUseStrict(req.Catalog)
	var tools []anthropicTool
	for _, t := range req.Catalog {
		wireSchema := t.Params
		if useStrict {
			var err error
			wireSchema, err = strictToolSchema(t.Params)
			if err != nil {
				return stepPlan{}, nil, err
			}
		}
		tools = append(tools, anthropicTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: wireSchema,
			Strict:      useStrict,
		})
	}

	maxTokens := profile.Tokens.MaxOutputTokens
	if maxTokens <= 0 {
		maxTokens = defaultAnthropicMaxTokens
	}
	// Prompt caching (at most four breakpoints): the tool list and the system prompt, which
	// never change in a conversation; the end of the earlier turns, which stays the same on
	// every step of a turn and starts the next turn's prefix; and the newest block, which the
	// next step reads back as its cached prefix. A prompt shorter than the model's minimum is
	// not cached and gets no error.
	if n := len(tools); n > 0 {
		tools[n-1].CacheControl = ephemeral()
	}
	var system []anthropicBlock
	if req.System != "" {
		system = []anthropicBlock{{Type: "text", Text: req.System, CacheControl: ephemeral()}}
	}
	last := blockRef{len(msgs) - 1, len(anthropicBlocks(msgs[len(msgs)-1])) - 1}
	if i := req.PriorMessages - 1; i >= 0 && i < len(at) && at[i].msg >= 0 && at[i] != last {
		anthropicBlocks(msgs[at[i].msg])[at[i].block].CacheControl = ephemeral()
	}
	anthropicBlocks(msgs[last.msg])[last.block].CacheControl = ephemeral()
	var outputConfig *anthropicOutputConfig
	if profile.ReasoningEffort != "" && anthropicSupportsEffort(req.ModelID) {
		outputConfig = &anthropicOutputConfig{Effort: profile.ReasoningEffort}
	}
	body, err := json.Marshal(anthropicRequest{
		Model:        req.ModelID,
		MaxTokens:    maxTokens,
		System:       system,
		Messages:     msgs,
		Tools:        tools,
		Stream:       req.Stream,
		Temperature:  profile.Sampling.Temperature,
		TopP:         profile.Sampling.TopP,
		OutputConfig: outputConfig,
	})
	if err != nil {
		return stepPlan{}, nil, err
	}
	return plan, body, nil
}

// anthropicHistoryMessages converts history to Messages API turns. Every turn carries a
// block list. Anthropic rejects text blocks that are empty or whitespace-only, so those
// are dropped, and a turn left with no blocks is dropped too. Adjacent blocks of the same
// role are merged into one turn, so dropping a turn never leaves two user turns in a row,
// and consecutive tool results share one user turn. A step whose calls fit the catalog
// (callsFit) sends each call as one tool_use block and each result as a tool_result block.
// Any other step, such as one with the null args of a cut call or a call to a tool that left
// the catalog, sends its calls and results in the text form, as text blocks.
func anthropicHistoryMessages(catalog []model.Tool, history []model.Message) ([]anthropicMessage, error) {
	out, _, err := anthropicHistoryBlocks(catalog, history)
	return out, err
}

// anthropicHistoryBlocks is anthropicHistoryMessages that also returns, for each history
// message, the last block it became, or msg -1 when it became none. Each history message
// passes appendBlocks exactly once.
func anthropicHistoryBlocks(catalog []model.Tool, history []model.Message) ([]anthropicMessage, []blockRef, error) {
	params := catalogParams(catalog)
	textCalls := make(map[string]string)
	var out []anthropicMessage
	at := make([]blockRef, 0, len(history))
	appendBlocks := func(role string, blocks []anthropicBlock) {
		if len(blocks) == 0 {
			at = append(at, blockRef{-1, -1})
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			prev, _ := out[n-1].Content.([]anthropicBlock)
			out[n-1].Content = append(prev, blocks...)
			at = append(at, blockRef{n - 1, len(prev) + len(blocks) - 1})
			return
		}
		out = append(out, anthropicMessage{Role: role, Content: blocks})
		at = append(at, blockRef{len(out) - 1, len(blocks) - 1})
	}
	textBlocks := func(text string) []anthropicBlock {
		if strings.TrimSpace(text) == "" {
			return nil
		}
		return []anthropicBlock{{Type: "text", Text: text}}
	}
	for _, m := range history {
		switch m.Role {
		case model.RoleUser:
			appendBlocks("user", textBlocks(m.Text))
		case model.RoleAssistant:
			if len(m.Calls) > 0 && !callsFit(m.Calls, params) {
				text, err := textFormCalls(m.Text, m.Calls)
				if err != nil {
					return nil, nil, err
				}
				for _, call := range m.Calls {
					textCalls[call.ID] = call.Name
				}
				appendBlocks("assistant", textBlocks(text))
				continue
			}
			blocks := textBlocks(m.Text)
			for _, call := range m.Calls {
				blocks = append(blocks, anthropicBlock{
					Type:  "tool_use",
					ID:    call.ID,
					Name:  call.Name,
					Input: call.Args,
				})
			}
			appendBlocks("assistant", blocks)
		case model.RoleTool:
			if name, ok := textCalls[m.CallID]; ok {
				appendBlocks("user", textBlocks(textFormResult(name, m.Result)))
				continue
			}
			appendBlocks("user", []anthropicBlock{{
				Type:      "tool_result",
				ToolUseID: m.CallID,
				Content:   string(m.Result),
			}})
		default:
			return nil, nil, fmt.Errorf("model: unknown role %q", m.Role)
		}
	}
	if len(out) == 0 {
		return nil, nil, errors.New("model: empty history")
	}
	return out, at, nil
}

// anthropicUsage is the usage object of a Messages response or message_start event.
// input_tokens counts only the prompt after the last cache breakpoint; the cached part is
// cache_read_input_tokens and the part written to the cache cache_creation_input_tokens.
type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	// The cache counts stay raw: a value of an unexpected shape costs only that count.
	CacheReadInputTokens     json.RawMessage `json:"cache_read_input_tokens"`
	CacheCreationInputTokens json.RawMessage `json:"cache_creation_input_tokens"`
}

// promptTokens is the whole prompt, cached or not, as other providers count it.
func (u anthropicUsage) promptTokens() int {
	return max(u.InputTokens, 0) + usageCount(u.CacheReadInputTokens) + usageCount(u.CacheCreationInputTokens)
}

// usageCount is a non-negative token count, or 0 for a value that is not one.
func usageCount(raw json.RawMessage) int {
	var n int
	if json.Unmarshal(raw, &n) != nil || n < 0 {
		return 0
	}
	return n
}

func stepAnthropicNonStreaming(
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
		Type    string `json:"type"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      anthropicUsage  `json:"usage"`
		Error      json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		return model.Outcome{}, ErrProviderError
	}
	if (len(parsed.Error) > 0 && string(parsed.Error) != "null") || parsed.Type == "error" {
		return model.Outcome{}, ErrProviderError
	}

	var textBuf strings.Builder
	var slots []*callSlot
	truncated := parsed.StopReason == anthropicStopMaxTokens
	for i, blk := range parsed.Content {
		switch blk.Type {
		case "text":
			textBuf.WriteString(blk.Text)
		case "tool_use":
			if len(slots) >= maxStepCalls {
				continue
			}
			slot := &callSlot{index: len(slots), name: blk.Name}
			slots = append(slots, slot)
			// The last block of a cut reply is the one the limit stopped. The API returns its
			// input already parsed, so the input cannot show where it was cut: it is dropped.
			if truncated && i == len(parsed.Content)-1 {
				slot.cut = true
				continue
			}
			if len(blk.Input) > maxToolArgBytes {
				return model.Outcome{}, ErrOutputTooLarge
			}
			if len(blk.Input) > 0 {
				slot.args.Write(blk.Input)
			} else {
				slot.args.WriteString("{}")
			}
		}
	}

	text := redactor.RedactString(stripLeakedToolXML(textBuf.String()))
	if len(text) > maxOut {
		return model.Outcome{}, ErrOutputTooLarge
	}
	out := model.Outcome{
		Text:   text,
		Finish: parsed.StopReason,
		Usage: model.Usage{
			PromptTokens: parsed.Usage.promptTokens(),
			OutputTokens: parsed.Usage.OutputTokens,
		},
	}
	out.Diag.CachedTokens = anthropicCachedTokens(resp.Body, false)
	out.Calls, err = nativeCalls(slots, redactor)
	return out, err
}

func stepAnthropicStreaming(
	ctx context.Context,
	p poster,
	plan stepPlan,
	maxOut int,
	onText func(string),
	redactor *Redactor,
) (model.Outcome, error) {
	stream, err := p.stream(ctx, plan.body, "text/event-stream")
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

	var out model.Outcome
	out.Streamed = true

	sink := newTextSink(redactor, maxOut, onText)

	var slots []*callSlot
	activeSlot := -1
	// lastTool is the slot of the last content block when that block is a kept tool_use,
	// else -1.
	lastTool := -1
	done := false

	rawLimit := maxOut * 8
	if rawLimit < minMaxRawWireBytes {
		rawLimit = minMaxRawWireBytes
	}
	reader := bufio.NewReaderSize(io.LimitReader(stream.Body, int64(rawLimit)+1), 32*1024)
	var rawRead int
	var eventBuf bytes.Buffer

	processEvent := func(data []byte) error {
		if len(bytes.TrimSpace(data)) == 0 {
			return nil
		}
		p.diag.event()
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Usage anthropicUsage `json:"usage"`
			} `json:"message"`
			ContentBlock struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(data, &ev); err != nil {
			return ErrProviderError
		}
		if (len(ev.Error) > 0 && string(ev.Error) != "null") || ev.Type == "error" {
			return ErrMidStreamError
		}
		switch ev.Type {
		case "message_start":
			out.Usage.PromptTokens = ev.Message.Usage.promptTokens()
			out.Diag.CachedTokens = anthropicCachedTokens(data, true)
		case "content_block_start":
			activeSlot, lastTool = -1, -1
			if ev.ContentBlock.Type == "tool_use" && len(slots) < maxStepCalls {
				slots = append(slots, &callSlot{index: len(slots), name: ev.ContentBlock.Name})
				activeSlot, lastTool = len(slots)-1, len(slots)-1
			}
		case "content_block_delta":
			switch ev.Delta.Type {
			case "text_delta":
				if ev.Delta.Text != "" {
					if err := sink.write(ev.Delta.Text); err != nil {
						return err
					}
				}
			case "input_json_delta":
				if activeSlot >= 0 && activeSlot < len(slots) {
					if slots[activeSlot].args.Len()+len(ev.Delta.PartialJSON) > maxToolArgBytes {
						return ErrOutputTooLarge
					}
					slots[activeSlot].args.WriteString(ev.Delta.PartialJSON)
				}
			}
		case "content_block_stop":
			activeSlot = -1
		case "message_delta":
			if ev.Delta.StopReason != "" {
				out.Finish = ev.Delta.StopReason
			}
			if ev.Usage.OutputTokens > 0 {
				out.Usage.OutputTokens = ev.Usage.OutputTokens
			}
		case "message_stop":
			done = true
		}
		return nil
	}

	for !done {
		line, err := reader.ReadString('\n')
		rawRead += len(line)
		if rawRead > rawLimit {
			out.Text = sink.full.String()
			return out, ErrOutputTooLarge
		}
		if len(line) > maxSSELineBytes {
			out.Text = sink.full.String()
			return out, ErrOutputTooLarge
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if eventBuf.Len() > 0 {
				if pErr := processEvent(eventBuf.Bytes()); pErr != nil {
					out.Text = sink.full.String()
					return out, pErr
				}
				eventBuf.Reset()
			}
		} else if strings.HasPrefix(trimmed, "data:") {
			payload := strings.TrimPrefix(trimmed, "data:")
			payload = strings.TrimPrefix(payload, " ")
			if eventBuf.Len()+len(payload) > maxSSEEventBytes {
				out.Text = sink.full.String()
				return out, ErrOutputTooLarge
			}
			if eventBuf.Len() > 0 {
				eventBuf.WriteByte('\n')
			}
			eventBuf.WriteString(payload)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if errors.Is(err, egress.ErrCanceled) || errors.Is(err, context.Canceled) {
				out.Stopped = true
				out.Text = sink.full.String()
				return out, nil
			}
			out.Text = sink.full.String()
			return out, err
		}
	}
	if !done && eventBuf.Len() > 0 {
		if pErr := processEvent(eventBuf.Bytes()); pErr != nil {
			out.Text = sink.full.String()
			return out, pErr
		}
	}
	if err := sink.flush(); err != nil {
		out.Text = sink.full.String()
		return out, err
	}
	out.Text = sink.full.String()
	if !done {
		out.Interrupted = true
		return out, ErrIncompleteStream
	}
	// The last block of a cut reply is the one the limit stopped. Its streamed input is the
	// model's raw JSON text, so input that was cut fails to parse and comes back null, and an
	// empty input stays empty instead of {}.
	if out.Finish == anthropicStopMaxTokens && lastTool >= 0 {
		slots[lastTool].cut = true
	}
	for _, s := range slots {
		if s.args.Len() == 0 && !s.cut {
			s.args.WriteString("{}")
		}
	}
	out.Calls, err = nativeCalls(slots, redactor)
	return out, err
}
