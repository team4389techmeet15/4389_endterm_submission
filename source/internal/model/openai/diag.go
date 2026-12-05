package openai

import (
	"encoding/json"
	"time"

	"accesslayer/internal/model"
)

// stepDiag collects what one Step call measured across its attempts. One goroutine uses it.
type stepDiag struct {
	start    time.Time
	attempts int
	first    time.Time
}

// event marks the first stream event of the call.
func (d *stepDiag) event() {
	if d != nil && d.first.IsZero() {
		d.first = time.Now()
	}
}

// fill sets the first byte time and the retry count of the call.
func (d *stepDiag) fill(out *model.Diag) {
	if !d.first.IsZero() {
		ms := d.first.Sub(d.start).Milliseconds()
		out.FirstByteMs = &ms
	}
	if d.attempts > 0 {
		retries := d.attempts - 1
		out.Retries = &retries
	}
}

// The cached-token count is decoded apart from the usage that the adapters already read, so a
// provider that sends an unexpected shape there changes nothing else of the step. Each one is
// nil when the field is absent, null or not an integer.

// readChatCachedTokens reads usage.prompt_tokens_details.cached_tokens of a Chat Completions
// usage object into cached. Like readUsage, it leaves cached as it is when raw is empty.
func readChatCachedTokens(raw json.RawMessage, cached **int) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var w struct {
		Details struct {
			Cached *int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	if json.Unmarshal(raw, &w) != nil {
		*cached = nil
		return
	}
	*cached = w.Details.Cached
}

// anthropicCachedTokens reads usage.cache_read_input_tokens of a Messages API response body.
// A message_start event carries the same usage under message.
func anthropicCachedTokens(body []byte, inMessage bool) *int {
	type usage struct {
		Cached *int `json:"cache_read_input_tokens"`
	}
	var w struct {
		Usage   usage `json:"usage"`
		Message struct {
			Usage usage `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(body, &w) != nil {
		return nil
	}
	if inMessage {
		return w.Message.Usage.Cached
	}
	return w.Usage.Cached
}

// responsesCachedTokens reads response.usage.input_tokens_details.cached_tokens of a
// Responses stream event.
func responsesCachedTokens(event []byte) *int {
	var w struct {
		Response struct {
			Usage struct {
				Details struct {
					Cached *int `json:"cached_tokens"`
				} `json:"input_tokens_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(event, &w) != nil {
		return nil
	}
	return w.Response.Usage.Details.Cached
}
