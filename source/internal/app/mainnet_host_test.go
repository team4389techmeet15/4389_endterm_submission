package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func secretDraftCount(a *API) int {
	a.draftMu.Lock()
	defer a.draftMu.Unlock()
	return len(a.secretDrafts)
}

// A known mainnet address is refused when the secure prompt returns, before it is held as a draft,
// so it is never tested, never stored and never reaches the Keychain.
func TestMainnetAddressRefusedBeforeCapture(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	refused := []string{
		"https://mainnet.infura.io/v3/synthetic-key",
		"https://eth-mainnet.g.alchemy.com/v2/synthetic-key",
		"https://cloudflare-eth.com",
		"https://ethereum-rpc.publicnode.com",
		"https://MAINNET.example.org",
	}
	for _, raw := range refused {
		keychainBefore := h.secrets.OpsCount()
		h.prompter.secretBytes = []byte(raw)
		res, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "mainnet_refused" {
			t.Fatalf("%s: CaptureSecret = %+v, %v; want mainnet_refused", raw, res, err)
		}
		// A plain sentence that does not echo the address, which can hold a key.
		if strings.Contains(apiErr.Message, "://") || strings.Contains(apiErr.Message, "synthetic-key") {
			t.Fatalf("%s: refusal %q repeats the address", raw, apiErr.Message)
		}
		if res.SecretDraftID != "" || secretDraftCount(h.api) != 0 {
			t.Fatalf("%s: a refused address is held as a draft", raw)
		}
		if got := h.secrets.OpsCount(); got != keychainBefore {
			t.Fatalf("%s: a refused address made %d Keychain calls", raw, got-keychainBefore)
		}
	}

	accepted := []string{
		"https://ethereum-sepolia-rpc.publicnode.com",
		"https://eth-sepolia.g.alchemy.com/v2/synthetic-key",
		"https://sepolia.infura.io/v3/synthetic-key",
		"https://mainnetwork.example.org",
		"http://127.0.0.1:8545",
	}
	for _, raw := range accepted {
		h.prompter.secretBytes = []byte(raw)
		if res, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "rpc_url"}); err != nil || !res.Confirmed {
			t.Fatalf("%s: CaptureSecret = %+v, %v; want a captured draft", raw, res, err)
		}
	}

	// The check is for network addresses only. A model server's name says nothing about a chain.
	h.prompter.secretBytes = []byte("https://mainnet.example.org/v1")
	if res, err := h.api.CaptureSecret(ctx, CaptureSecretRequest{Kind: "model_base_url"}); err != nil || !res.Confirmed {
		t.Fatalf("model base URL on a mainnet-named host = %+v, %v; want a captured draft", res, err)
	}
}
