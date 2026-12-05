package app

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/thread"
)

// errHop answers every fetch hop with one error.
type errHop struct{ err error }

func (h errHop) Get(context.Context, string) (*egress.FetchResponse, error) { return nil, h.err }

// A page over the read limit and a site whose secure connection fails are reported to the
// model as what they are, with no retry, not as an internal failure.
func TestFetchErrorsReachTheModelAsTheirCause(t *testing.T) {
	for want, hopErr := range map[string]error{failPageTooLarge.code: egress.ErrBodyTooLarge, failTLSFailed.code: egress.ErrTLSFailed} {
		h := newTestHarness(t)
		coord, screened, err := h.api.screenUserTurn(t.Context(), newConversation(t, h), 1, "Read https://docs.example.org/guide", nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
		h.api.fetchHopOverride = errHop{hopErr}
		h.prompter.confirmAllow = true
		_, err = scope.openLink(t.Context(), json.RawMessage(`{"url":"https://docs.example.org/guide"}`))
		var failure toolFailure
		if !errors.As(err, &failure) || failure.code != want {
			t.Fatalf("hop error %v: %v, want %s", hopErr, err, want)
		}
		if res, _ := toolResult(t.Context(), h.api, webOpenLinkTool, err); res.Code != want || res.Retry != "never" {
			t.Fatalf("hop error %v: result %+v", hopErr, res)
		}
	}
}
