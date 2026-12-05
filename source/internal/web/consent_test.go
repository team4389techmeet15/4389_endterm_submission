package web

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/urlgate"
)

func sampleRequest() Request {
	return Request{
		ConversationID: "conv-1",
		TurnID:         "turn-1",
		RequestID:      "req-1",
		Sites: []Site{
			{
				Ref:         "a",
				URL:         "https://uniswap-airdrop.com/",
				Host:        "uniswap-airdrop.com",
				Domain:      "uniswap-airdrop.com",
				Reason:      urlgate.ReasonBrandCombo,
				Suggestions: []string{"uniswap.org"},
				MustType:    true,
				CanRemember: false,
			},
			{
				Ref:         "b",
				URL:         "https://some-new-dapp.xyz/",
				Host:        "some-new-dapp.xyz",
				Domain:      "some-new-dapp.xyz",
				Reason:      urlgate.ReasonUnknown,
				MustType:    false,
				CanRemember: true,
			},
		},
	}
}

func TestDecideSuccessSiteOrder(t *testing.T) {
	r := sampleRequest()
	before := sampleRequest()
	out, err := r.Decide([]Choice{
		{Ref: "b", Action: "skip", Domain: "some-new-dapp.xyz", Remember: true},
		{Ref: "a", Action: "use", Domain: "uniswap.org", Typed: "ignored"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Decided() || r.Decided() {
		t.Fatalf("decided out=%v in=%v", out.Decided(), r.Decided())
	}
	if out.Choices[0].Ref != "a" || out.Choices[1].Ref != "b" {
		t.Fatalf("order: %+v", out.Choices)
	}
	if !reflect.DeepEqual(r, before) {
		t.Fatal("receiver mutated")
	}
}

func TestDecideKeepMustTypeAndCanRemember(t *testing.T) {
	r := sampleRequest()
	// Wrong typed confirmation must fail.
	_, err := r.Decide([]Choice{
		{Ref: "a", Action: "keep", Domain: "uniswap-airdrop.com", Typed: "nope"},
		{Ref: "b", Action: "keep", Domain: "some-new-dapp.xyz"},
	})
	if !errors.Is(err, ErrChoice) {
		t.Fatalf("wrong typed got %v, want ErrChoice", err)
	}

	// Correct typed confirmation with Remember: false succeeds for lookalike,
	// and Remember: true succeeds for ReasonUnknown.
	out, err := r.Decide([]Choice{
		{Ref: "a", Action: "keep", Domain: "uniswap-airdrop.com", Typed: "  UNISWAP-AIRDROP.com ", Remember: false},
		{Ref: "b", Action: "keep", Domain: "some-new-dapp.xyz", Remember: true},
	})
	if err != nil || !out.Decided() {
		t.Fatalf("got %v", err)
	}

	// Remember: true on lookalike MUST be refused even with valid typed domain.
	_, err = r.Decide([]Choice{
		{Ref: "a", Action: "keep", Domain: "uniswap-airdrop.com", Typed: "uniswap-airdrop.com", Remember: true},
		{Ref: "b", Action: "keep", Domain: "some-new-dapp.xyz"},
	})
	if !errors.Is(err, ErrChoice) {
		t.Fatalf("remember on BRAND_COMBO got %v, want ErrChoice", err)
	}
}

func TestDecideRefusesRememberOnAllDisallowedReasons(t *testing.T) {
	disallowed := []urlgate.Reason{
		"",
		urlgate.ReasonHomoglyph,
		urlgate.ReasonFlagged,
		urlgate.ReasonUserFlagged,
		urlgate.ReasonTypo,
		urlgate.ReasonAmbiguousTypo,
		urlgate.ReasonTLDSwap,
		urlgate.ReasonAmbiguousTLDSwap,
		urlgate.ReasonBrandCombo,
		urlgate.ReasonBrandInSubdomain,
		urlgate.ReasonBrandOnHosting,
		urlgate.ReasonIPLiteral,
		urlgate.ReasonNoPublicSuffix,
		urlgate.ReasonBadScheme,
		urlgate.ReasonInvalidHost,
	}
	for _, reason := range disallowed {
		req := Request{
			Sites: []Site{{
				Ref:         "s1",
				URL:         "https://evil.example/",
				Host:        "evil.example",
				Domain:      "evil.example",
				Reason:      reason,
				MustType:    false,
				CanRemember: true, // forged true must STILL be refused by Reason.CanRemember()
			}},
		}
		_, err := req.Decide([]Choice{{
			Ref:      "s1",
			Action:   "keep",
			Domain:   "evil.example",
			Typed:    "evil.example",
			Remember: true,
		}})
		if !errors.Is(err, ErrChoice) {
			t.Errorf("reason=%q: keep+Remember succeeded (%v), want ErrChoice", reason, err)
		}
	}

	// Also verify Reason.MustType() is enforced even when Site.MustType is left false.
	req := Request{
		Sites: []Site{{
			Ref:      "h1",
			URL:      "https://xn--uniswp-7nf.org/",
			Host:     "uniswаp.org",
			Domain:   "uniswаp.org",
			Reason:   urlgate.ReasonHomoglyph,
			MustType: false,
		}},
	}
	if _, err := req.Decide([]Choice{{Ref: "h1", Action: "keep", Domain: "uniswаp.org"}}); !errors.Is(err, ErrChoice) {
		t.Fatalf("forged MustType=false on HOMOGLYPH was not caught: %v", err)
	}

	// ALLOW_FEED and UNKNOWN allow keep+Remember.
	for _, reason := range []urlgate.Reason{urlgate.ReasonUnknown, urlgate.ReasonAllowFeed} {
		okReq := Request{
			Sites: []Site{{
				Ref:         "ok1",
				URL:         "https://someprotocol.fi/",
				Host:        "someprotocol.fi",
				Domain:      "someprotocol.fi",
				Reason:      reason,
				CanRemember: true,
			}},
		}
		if _, err := okReq.Decide([]Choice{{Ref: "ok1", Action: "keep", Domain: "someprotocol.fi", Remember: true}}); err != nil {
			t.Errorf("reason=%q: keep+Remember failed unexpectedly: %v", reason, err)
		}
	}
}

func TestSiteFromVerdictSetsCanRemember(t *testing.T) {
	homoglyph := urlgate.Verdict{
		Fetchable:   true,
		Trusted:     false,
		Reason:      urlgate.ReasonHomoglyph,
		Host:        "uniswаp.org",
		Domain:      "uniswаp.org",
		URL:         "https://xn--uniswp-7nf.org/",
		Suggestions: []string{"uniswap.org"},
		MustType:    true,
	}
	s := SiteFromVerdict("ref1", homoglyph)
	if s.CanRemember || !s.MustType || s.Reason != urlgate.ReasonHomoglyph {
		t.Fatalf("unexpected site from homoglyph verdict: %+v", s)
	}

	unknown := urlgate.Verdict{
		Fetchable: true,
		Trusted:   false,
		Reason:    urlgate.ReasonUnknown,
		Host:      "newdapp.xyz",
		Domain:    "newdapp.xyz",
		URL:       "https://newdapp.xyz/",
		MustType:  false,
	}
	s2 := SiteFromVerdict("ref2", unknown)
	if !s2.CanRemember || s2.MustType {
		t.Fatalf("unexpected site from unknown verdict: %+v", s2)
	}
}

func TestDecideInvalid(t *testing.T) {
	cases := map[string][]Choice{
		"missing":     {{Ref: "b", Action: "skip"}},
		"duplicate":   {{Ref: "a", Action: "skip"}, {Ref: "a", Action: "skip"}, {Ref: "b", Action: "skip"}},
		"unknownref":  {{Ref: "a", Action: "skip"}, {Ref: "z", Action: "skip"}},
		"unknownact":  {{Ref: "a", Action: "nuke"}, {Ref: "b", Action: "skip"}},
		"badusedom":   {{Ref: "a", Action: "use", Domain: "evil.com"}, {Ref: "b", Action: "skip"}},
		"useremember": {{Ref: "a", Action: "use", Domain: "uniswap.org", Remember: true}, {Ref: "b", Action: "skip"}},
		"nil":         nil,
	}
	for name, c := range cases {
		r := sampleRequest()
		out, err := r.Decide(c)
		if !errors.Is(err, ErrChoice) {
			t.Errorf("%s: err %v", name, err)
		}
		if out.Decided() || out.Sites != nil || r.Decided() || !reflect.DeepEqual(r, sampleRequest()) {
			t.Errorf("%s: state leaked", name)
		}
	}
}

func TestDecideZeroSites(t *testing.T) {
	r := Request{}
	if r.Decided() {
		t.Fatal("decided before")
	}
	out, err := r.Decide(nil)
	if err != nil || !out.Decided() || out.Choices == nil {
		t.Fatalf("got %v %+v", err, out)
	}
	if _, err := r.Decide([]Choice{{Ref: "a", Action: "skip"}}); !errors.Is(err, ErrChoice) {
		t.Fatalf("got %v", err)
	}
}

func TestDecideKeepAndSkipMustNameSiteDomain(t *testing.T) {
	cases := map[string][]Choice{
		"keepmissing": {{Ref: "a", Action: "skip", Domain: "uniswap-airdrop.com"}, {Ref: "b", Action: "keep"}},
		"keepwrong":   {{Ref: "a", Action: "skip", Domain: "uniswap-airdrop.com"}, {Ref: "b", Action: "keep", Domain: "evil.example"}},
		"skipmissing": {{Ref: "a", Action: "skip"}, {Ref: "b", Action: "keep", Domain: "some-new-dapp.xyz"}},
		"skipwrong":   {{Ref: "a", Action: "skip", Domain: "uniswap.org"}, {Ref: "b", Action: "keep", Domain: "some-new-dapp.xyz"}},
	}
	for name, c := range cases {
		if _, err := sampleRequest().Decide(c); !errors.Is(err, ErrChoice) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	if _, err := sampleRequest().Decide([]Choice{
		{Ref: "a", Action: "skip", Domain: "uniswap-airdrop.com"},
		{Ref: "b", Action: "keep", Domain: "some-new-dapp.xyz"},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestScreenSearchQuery(t *testing.T) {
	allowed := []string{
		"ethereum sepolia faucet",
		"uniswap v4 hooks architecture",
		"erc20 transfer selector 0xa9059cbb",
		"eip-1559 base fee formula",
		"bearer authentication oauth2",
		"ERC20 bearer instrument",
		"Bearer authorization flow",
		"eth_123456 error code",
		"eip_155900 discussion",
		"tx_deadbeef example",
		strings.Repeat("a", MaxSearchQueryBytes),
	}
	for _, q := range allowed {
		got, err := ScreenSearchQuery(q, nil)
		if err != nil || got != q {
			t.Errorf("ScreenSearchQuery(%q) = %q, %v; want allowed", q, got, err)
		}
	}

	rejected := []struct {
		name  string
		query string
	}{
		{"empty", ""},
		{"spaces", "    "},
		{"over_200_bytes", strings.Repeat("a", MaxSearchQueryBytes+1)},
		{"invalid_utf8", string([]byte{0xff, 0xfe, 'a'})},
		{"newline", "uniswap\nairdrop"},
		{"null_byte", "uniswap\x00docs"},
		{"vault_handle", "balance of [[addr_1]]"},
		{"vault_handle_fullwidth", "balance of ［［addr_1］］"},
		{"layer2a_addr_bracket", "lookup [ADDR_1] balance"},
		{"layer2a_ext_addr_bracket", "lookup [EXT_ADDR_2]"},
		{"layer2a_contact_bracket", "send to [CONTACT_3]"},
		{"layer2a_tx_bracket", "status of [TX_4]"},
		{"layer2a_ext_tx_bracket", "status of [EXT_TX_5]"},
		{"layer2a_url_bracket", "open [URL_6]"},
		{"layer2a_ext_url_bracket", "open [EXT_URL_7]"},
		{"layer2a_my_wallet_bracket", "history for [MY_WALLET]"},
		{"layer2a_handle_lowercase", "balance for [ext_addr_12]"},
		{"layer2a_handle_bare", "balance of ADDR_1"},
		{"layer2a_my_wallet_bare", "check my_wallet nonce"},
		{"layer2a_handle_fullwidth", "check ［ADDR_1］"},
		{"layer2a_handle_zero_width", "check [AD\u200bDR_1]"},
		{"layer2a_amt_bracket", "value [AMT_1]"},
		{"layer2a_amt_bare", "value AMT_1"},
		{"layer2a_name_bracket", "lookup [NAME_2]"},
		{"layer2a_name_bare", "lookup NAME_2"},
		{"layer2a_amt_zero_width", "check [A\u200bMT_1]"},
		{"url_handle", "fetch u_abcdef12"},
		{"draft_handle", "fetch draft_abcdef12"},
		{"conv_handle", "fetch conv_01234567"},
		{"fill_handle", "fetch fill_0123456789abcdef"},
		{"ent_c_handle", "fetch ent_c_01234567"},
		{"ent_w_handle", "fetch ent_w_01234567"},
		{"mdraft_handle", "fetch mdraft_abcdef12"},
		{"rdraft_handle", "fetch rdraft_abcdef12"},
		{"card_chat_handle", "fetch card_chat_abcdef12"},
		{"shortened_addr_dots", "lookup 0xf058...641d"},
		{"shortened_addr_two_dots", "lookup 0xf058..641d"},
		{"shortened_addr_ellipsis", "lookup 0xf058\u2026641d"},
		{"shortened_addr_upper_8hex", "lookup 0x71C765EC\u2026B5f6d897"},
		{"shortened_addr_fullwidth", "lookup ０ｘf058\u2026641d"},
		{"shortened_addr_zero_width", "lookup 0xf0\u200b58\u2026641d"},
		{"eth_address", "check 0x71C7656EC7ab88b098defB751B7401B5f6d8976F"},
		{"eth_address_grouped", "check 0x71C7 656E C7ab 88b0 98de fB75 1B74 01B5 f6d8 976F"},
		{"eth_address_zero_width", "check 0x71\u200bC7656EC7ab88b098defB751B7401B5f6d8976F"},
		{"eth_address_fullwidth", "check ０ｘ71C7656EC7ab88b098defB751B7401B5f6d8976F"},
		{"eth_address_bare40", "check 71C7656EC7ab88b098defB751B7401B5f6d8976F"},
		{"private_key_64hex", "key 0x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{"private_key_bare64", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{"xprv", "xprv9s21ZrQH143K3QTDL4LXw2F7HEK3wJUD2nW2nRk4stbPy6cq3jPPqjiChkVvvNKmPGJxWUtg6LnF5kejMRNNU3TGtRBeJgk33yuGBxrMPHi"},
		{"xpub", "xpub661MyMwAqRbcFtXgS5sYJABqqG9YLmC4Q1Rdap9gSE8NqtwybGhePY2gZ29ESFjqJoCu1Rupje8YtGqsefD265TMg7usUDFdp6W1EGMcet8"},
		{"wif", "5HueCGU8rMjxEXxiPuD5BDku4MkFqeZyd4dZ1jvhTVqvbTLvyTJ"},
		{"pem_key", "-----BEGIN PRIVATE KEY-----"},
		{"api_key_openrouter", "sk-or-v1-0123456789abcdef0123456789abcdef"},
		{"api_key_github", "ghp_1234567890abcdef1234567890abcdef1234"},
		{"api_key_aws", "AKIAIOSFODNN7EXAMPLE"},
		{"bearer_token", "Bearer eyJhbGciOiJIUzI1NiJ9.payload"},
		{"bearer_mixed_case_digits", "Bearer AbCdEfGh12"},
		{"bearer_underscore_token", "Bearer tok_live_987654"},
		{"labeled_secret", "private key: supersecretvalue"},
		{"labeled_mnemonic", "mnemonic=word1 word2 word3"},
		{"url_creds", "https://alice:hunter2@example.com/path"},
		{"keystore_json", `{"crypto":{"ciphertext":"abcd"}}`},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ScreenSearchQuery(tc.query, nil)
			if !errors.Is(err, ErrSearchQuery) {
				t.Fatalf("ScreenSearchQuery(%s) err = %v, want ErrSearchQuery", tc.name, err)
			}
			if tc.query != "" && len(tc.query) > 4 && strings.Contains(err.Error(), tc.query) {
				t.Fatalf("error echoed raw sensitive query: %v", err)
			}
		})
	}

	// Custom QueryScreener (e.g. privacy/guard BIP-39 screening) also blocks without echoing.
	customErr := errors.New("seed phrase detected")
	_, err := ScreenSearchQuery("abandon abandon abandon about", func(string) error { return customErr })
	if !errors.Is(err, ErrSearchQuery) {
		t.Fatalf("custom screener err = %v, want ErrSearchQuery", err)
	}
	if strings.Contains(err.Error(), "abandon") {
		t.Fatalf("error echoed query: %v", err)
	}
}

func TestSearchQueryConsentLifecycle(t *testing.T) {
	corrID, err := core.NewCorrelationID()
	if err != nil {
		t.Fatal(err)
	}

	// Empty request ID rejected.
	if _, err := NewSearchQueryConsent("", "uniswap v4", "https://searx.example", true, corrID, nil); !errors.Is(err, ErrSearchConsent) {
		t.Fatalf("empty requestID err = %v, want ErrSearchConsent", err)
	}

	// Sensitive query rejected before consent creation.
	if _, err := NewSearchQueryConsent("req-1", "sk-or-v1-0123456789abcdef0123456789abcdef", "https://searx.example", true, corrID, nil); !errors.Is(err, ErrSearchQuery) {
		t.Fatalf("secret query err = %v, want ErrSearchQuery", err)
	}

	pending, err := NewSearchQueryConsent("req-1", "  uniswap v4 docs  ", "https://searx.example", true, corrID, nil)
	if err != nil {
		t.Fatalf("NewSearchQueryConsent: %v", err)
	}
	if pending.Query != "uniswap v4 docs" || pending.Approved() {
		t.Fatalf("unexpected pending consent: %+v", pending)
	}
	if err := pending.ValidateForDispatch(nil); !errors.Is(err, ErrSearchConsent) {
		t.Fatalf("unapproved ValidateForDispatch err = %v, want ErrSearchConsent", err)
	}

	// Mismatched request ID or query swap must fail.
	if _, err := pending.Decide(SearchQueryDecision{RequestID: "req-other", Query: pending.Query, Approved: true}); !errors.Is(err, ErrSearchConsent) {
		t.Fatalf("mismatched reqID err = %v, want ErrSearchConsent", err)
	}
	if _, err := pending.Decide(SearchQueryDecision{RequestID: "req-1", Query: "different query", Approved: true}); !errors.Is(err, ErrSearchConsent) {
		t.Fatalf("swapped query err = %v, want ErrSearchConsent", err)
	}

	// Explicit rejection records decision but fails Approved/ValidateForDispatch.
	denied, err := pending.Decide(SearchQueryDecision{RequestID: "req-1", Query: pending.Query, Approved: false})
	if err != nil {
		t.Fatalf("Decide reject: %v", err)
	}
	if denied.Approved() || pending.Decision != nil {
		t.Fatalf("denied=%+v pending=%+v", denied, pending)
	}
	if err := denied.ValidateForDispatch(nil); !errors.Is(err, ErrSearchConsent) {
		t.Fatalf("denied ValidateForDispatch err = %v, want ErrSearchConsent", err)
	}

	// Explicit approval passes ValidateForDispatch without mutating pending.
	approved, err := pending.Decide(SearchQueryDecision{RequestID: "req-1", Query: pending.Query, Approved: true})
	if err != nil {
		t.Fatalf("Decide approve: %v", err)
	}
	if !approved.Approved() || pending.Approved() {
		t.Fatalf("approved=%v pending=%v", approved.Approved(), pending.Approved())
	}
	if err := approved.ValidateForDispatch(nil); err != nil {
		t.Fatalf("ValidateForDispatch: %v", err)
	}

	// Manually forged SearchQueryConsent with an address cannot pass ValidateForDispatch.
	forged := SearchQueryConsent{
		RequestID: "req-forged",
		Query:     "0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
		Decision: &SearchQueryDecision{
			RequestID: "req-forged",
			Query:     "0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
			Approved:  true,
		},
	}
	if err := forged.ValidateForDispatch(nil); !errors.Is(err, ErrSearchQuery) {
		t.Fatalf("forged address consent err = %v, want ErrSearchQuery", err)
	}
}

func TestScreenFetchURLGitCommitsAndHandles(t *testing.T) {
	const sha = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	allowed := []string{
		"https://github.com/ethereum/go-ethereum/commit/" + sha,
		"https://github.com/ethereum/go-ethereum/commits/" + sha,
		"https://raw.githubusercontent.com/ethereum/go-ethereum/" + sha + "/README.md",
		"https://raw.githubusercontent.com/ethereum/go-ethereum/raw/" + sha + "/README.md",
		"https://gitlab.com/org/repo/-/blob/" + sha + "/main.go",
	}
	for _, u := range allowed {
		if err := ScreenFetchURL(u, nil); err != nil {
			t.Errorf("ScreenFetchURL(%q) = %v, want nil", u, err)
		}
	}

	rejected := []string{
		"https://github.com/ethereum/go-ethereum/commit/0x71C7656EC7ab88b098defB751B7401B5f6d8976F",
		"https://github.com/ethereum/go-ethereum/commit/" + sha + "?addr=71C7656EC7ab88b098defB751B7401B5f6d8976F",
		"https://github.com/org/repo/commit/" + sha + "/0x71c7%20656e%20c7ab%2088b0%2098de%20fb75%201b74%2001b5%20f6d8%20976f",
		"https://github.com/org/repo/commit/" + sha + "#0x71c7%20656e%20c7ab%2088b0%2098de%20fb75%201b74%2001b5%20f6d8%20976f",
		"https://github.com/org/repo/commit/" + sha + "/commit/71C7656EC7ab88b098defB751B7401B5f6d8976F",
		"https://user@github.com/ethereum/go-ethereum/commit/" + sha,
		"https://example.com/commit/" + sha,
		"https://example.com/docs?x=[AMT_1]",
		"https://example.com/docs?x=AMT_1",
		"https://example.com/docs?x=[NAME_1]",
		"https://example.com/docs?x=NAME_1",
	}
	for _, u := range rejected {
		if err := ScreenFetchURL(u, nil); !errors.Is(err, ErrChoice) {
			t.Errorf("ScreenFetchURL(%q) = %v, want ErrChoice", u, err)
		}
	}
}
