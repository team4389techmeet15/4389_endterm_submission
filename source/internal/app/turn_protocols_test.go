package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/egress"

	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/turn"
	"accesslayer/internal/urlgate"
)

// protocol_lookup answers from the pinned list, and its links become readable in this turn
// like search results.
func TestProtocolLookupGivesReadableSiteHandles(t *testing.T) {
	h := newTestHarness(t)
	conv := newConversation(t, h)
	coord, screened, err := h.api.screenUserTurn(t.Context(), conv, 1, "stake on lido", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
	tool := scope.protocolTool()

	res, err := tool.Exec(t.Context(), model.Call{Name: protocolLookupTool, Args: json.RawMessage(`{"name":"Lido"}`)})
	if err != nil || res.Status != turn.StatusOK {
		t.Fatalf("lookup = %+v, %v", res, err)
	}
	var out struct{ Protocols []protocolMatch }
	if err := json.Unmarshal(res.Data, &out); err != nil || len(out.Protocols) == 0 {
		t.Fatalf("result = %s, %v", res.Data, err)
	}
	lido := out.Protocols[0]
	// The name is DefiLlama's text, so it reaches the model as web text.
	if lido.Name != vault.DataOpenMarker+"Lido"+vault.DataCloseMarker {
		t.Fatalf("first match = %+v", lido)
	}
	for handle, want := range map[string]string{lido.Site: "https://lido.fi/", lido.LLMsTxt: "https://lido.fi/llms.txt"} {
		if !vault.ExternalHandleRe.MatchString(handle) || scope.discoveredURLs[handle] != want {
			t.Errorf("%q is not a readable handle for %s: %v", handle, want, scope.discoveredURLs)
		}
	}

	res, err = tool.Exec(t.Context(), model.Call{Name: protocolLookupTool, Args: json.RawMessage(`{"name":"No Such Protocol Here"}`)})
	if err != nil || res.Code != "protocol_unknown" {
		t.Fatalf("unknown protocol = %+v, %v", res, err)
	}
	res, err = tool.Exec(t.Context(), model.Call{Name: protocolLookupTool, Args: json.RawMessage(`{"name":"[ADDR_1]"}`)})
	if err != nil || res.Code != turn.CodeInvalidArguments {
		t.Fatalf("handle as a name = %+v, %v", res, err)
	}
}

// A link found in a page may be read only on a pinned protocol's own site (DA-66).
func TestOfficialSiteLinks(t *testing.T) {
	gate, err := urlgate.Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	for link, want := range map[string]bool{
		"https://aave.com/docs/resources/addresses": true,
		"https://docs.lido.fi/deployed-contracts":   true,
		"https://docs.fluid.io/contracts":           true,
		// app.uniswap.org is pinned, so the rest of uniswap.org is Uniswap's too.
		"https://docs.uniswap.org/contracts/v3":  true,
		"http://docs.lido.fi/deployed-contracts": false,
		"https://aave.com.evil.example/docs":     false,
		"https://aave-docs.example/addresses":    false,
		"https://github.com/aave/aave-v3-core":   false,
		"https://medium.com/@aave/post":          false,
		// A pinned site whose host publishes anyone's pages never counts.
		"https://zora.co/@someone": false,
	} {
		if got := officialSiteLink(t.Context(), gate, link); got != want {
			t.Errorf("%s: %v, want %v", link, got, want)
		}
	}
}

// web_fetch_page asks before it reads a link from a page that is not on a pinned protocol's
// site, and says so in the confirmation (DA-122). A declined link is never fetched.
func TestFetchAsksForAnOffSiteLinkFromAPage(t *testing.T) {
	h := newTestHarness(t)
	coord, screened, err := h.api.screenUserTurn(t.Context(), newConversation(t, h), 1, "read aave docs", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
	page, err := coord.ScreenWebText(t.Context(), 1, "Addresses are at https://docs.example-vendor.org/addresses")
	if err != nil {
		t.Fatal(err)
	}
	link := vault.ExternalHandleRe.FindString(page.Text)
	if link == "" {
		t.Fatalf("page = %q", page.Text)
	}
	h.api.fetchHopOverride = failingHop{t}
	h.prompter.mu.Lock()
	h.prompter.confirmAllow = false
	h.prompter.mu.Unlock()
	_, err = scope.fetchPage(t.Context(), json.RawMessage(`{"url":"`+link+`"}`))
	var declined declinedError
	if !errors.As(err, &declined) {
		t.Fatalf("off-site link: %v", err)
	}
	dialog := h.prompter.lastConfirm()
	if dialog.Message != "docs.example-vendor.org" || !strings.HasPrefix(dialog.Detail, offSiteLinkNote) ||
		!strings.Contains(dialog.Detail, "https://docs.example-vendor.org/addresses") {
		t.Fatalf("dialog = %+v", dialog)
	}
}

// failingHop fails the test if a fetch reaches the network.
type failingHop struct{ t *testing.T }

func (h failingHop) Get(_ context.Context, rawURL string) (*egress.FetchResponse, error) {
	h.t.Errorf("fetched %s", rawURL)
	return nil, errors.New("no network in this test")
}
