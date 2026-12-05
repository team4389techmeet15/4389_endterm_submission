package walletbridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// testDelegation is a signed root delegation from delegator to the test session key,
// with one caveat, in the shape grants.BuildDisablePayload passes.
func testDelegation(t *testing.T, delegator string) build.Delegation {
	t.Helper()
	owner, err := core.ParseAddress(delegator)
	if err != nil {
		t.Fatal(err)
	}
	session, err := core.ParseAddress(testSessionValid)
	if err != nil {
		t.Fatal(err)
	}
	enforcer := registry.FrameworkAddress(registry.TimestampEnforcer)
	var authority [32]byte
	for i := range authority {
		authority[i] = 0xff
	}
	return build.Delegation{
		Delegate:  session,
		Delegator: owner,
		Authority: authority,
		Caveats:   []build.Caveat{{Enforcer: enforcer, Terms: bytes.Repeat([]byte{0x11}, 32), Args: nil}},
		Salt:      core.UnitsFromUint64(7),
		Signature: bytes.Repeat([]byte{0x22}, 65),
	}
}

func testDisableData(t *testing.T, delegator string) []byte {
	t.Helper()
	pl, err := build.Disable(core.Sepolia, testDelegation(t, delegator))
	if err != nil {
		t.Fatal(err)
	}
	return pl.Data
}

func validDisableGrantRequest(t *testing.T) DisableGrantRequest {
	t.Helper()
	return DisableGrantRequest{
		From:     testAddrValid,
		To:       registry.FrameworkAddress(registry.DelegationManager).Checksum(),
		ChainID:  core.Sepolia,
		Data:     testDisableData(t, testAddrValid),
		GasLimit: 90_000,
		Terms: GrantTerms{
			Asset:         "USDC",
			Amount:        "50000000",
			Recipient:     testRecipientValid,
			Decimals:      6,
			PeriodSeconds: 86400,
			ExpiresAt:     1792592000,
		},
	}
}

func x402DisableGrantRequest(t *testing.T, from string, chainID core.ChainID) DisableGrantRequest {
	t.Helper()
	req := validDisableGrantRequest(t)
	req.From, req.ChainID = from, chainID
	req.Terms.Recipient, req.Terms.X402 = "", true
	reg, err := registry.Load(chainID)
	if err != nil {
		t.Fatal(err)
	}
	usdc, ok := reg.BySymbol("USDC")
	if !ok {
		t.Fatal("fixture chain has no USDC")
	}
	d := testDelegation(t, from)
	nonce := core.UnitsFromUint64(1)
	g := build.Grant{Owner: d.Delegator, Session: d.Delegate, Token: usdc.Address,
		PeriodAmount: core.UnitsFromUint64(50_000_000), PeriodSeconds: req.Terms.PeriodSeconds,
		Start: 1790000000, Expiry: req.Terms.ExpiresAt, Nonce: &nonce, X402: true}
	d.Caveats, err = g.Caveats()
	if err != nil {
		t.Fatal(err)
	}
	pl, err := build.Disable(chainID, d)
	if err != nil {
		t.Fatal(err)
	}
	req.Data = pl.Data
	return req
}

// startDisableGrant runs StartDisableGrant on a fresh in-process bridge and reports
// whether the browser was opened.
func startDisableGrant(t *testing.T, req DisableGrantRequest) (Operation, bool, error) {
	t.Helper()
	opened := false
	b := newTestInProcessBridge(t, Config{
		OpenURL: func(context.Context, string, string) error { opened = true; return nil },
	})
	op, err := b.StartDisableGrant(context.Background(), "com.google.Chrome", req)
	return op, opened, err
}

func expectDisableGrantRefused(t *testing.T, name string, req DisableGrantRequest) {
	t.Helper()
	_, opened, err := startDisableGrant(t, req)
	if !errors.Is(err, ErrInvalidDisableGrantRequest) {
		t.Errorf("%s: err = %v, want ErrInvalidDisableGrantRequest", name, err)
	}
	if opened {
		t.Errorf("%s: the browser was opened for a refused request", name)
	}
}

func TestDisableGrantRefusesOtherTarget(t *testing.T) {
	for name, to := range map[string]string{
		"listed_token":         testTokenUSDC,
		"other_framework":      registry.FrameworkAddress(registry.EIP7702StatelessDeleGator).Checksum(),
		"manager_lowercase":    strings.ToLower(registry.FrameworkAddress(registry.DelegationManager).Checksum()),
		"zero":                 "0x0000000000000000000000000000000000000000",
		"empty":                "",
		"the_sender_itself":    testAddrValid,
		"manager_with_garbage": registry.FrameworkAddress(registry.DelegationManager).Checksum() + "00",
	} {
		req := validDisableGrantRequest(t)
		req.To = to
		expectDisableGrantRefused(t, name, req)
	}
}

func TestDisableGrantRefusesOtherDelegator(t *testing.T) {
	req := validDisableGrantRequest(t)
	req.Data = testDisableData(t, testRecipientValid)
	expectDisableGrantRefused(t, "delegation_of_another_account", req)

	// The sender must equal the delegator exactly, and must be a strict EIP-55 address.
	req = validDisableGrantRequest(t)
	req.From = testAddrLower
	expectDisableGrantRefused(t, "lowercase_sender", req)
}

func TestDisableGrantRefusesValue(t *testing.T) {
	req := validDisableGrantRequest(t)
	req.ValueWei = core.UnitsFromUint64(1)
	expectDisableGrantRefused(t, "one_wei", req)
}

func TestDisableGrantRefusesBadCalldata(t *testing.T) {
	good := testDisableData(t, testAddrValid)
	cases := map[string][]byte{
		"empty":           nil,
		"selector_only":   good[:4],
		"other_selector":  append([]byte{0xce, 0xf6, 0xd2, 0x09}, good[4:]...),
		"trailing_word":   append(bytes.Clone(good), make([]byte, 32)...),
		"truncated":       good[:len(good)-1],
		"head_offset_40":  func() []byte { d := bytes.Clone(good); d[4+31] = 0x40; return d }(),
		"erc20_transfer":  makeERC20TransferCalldata(t, testRecipientValid, core.UnitsFromUint64(1)),
		"dirty_delegator": func() []byte { d := bytes.Clone(good); d[4+32+32] = 0x01; return d }(),
	}
	for name, data := range cases {
		req := validDisableGrantRequest(t)
		req.Data = data
		expectDisableGrantRefused(t, name, req)
	}
}

func TestDisableGrantGasHintBounds(t *testing.T) {
	for _, gas := range []uint64{0, MinCallGasLimit - 1, MaxCallGasLimit + 1, 1 << 25} {
		req := validDisableGrantRequest(t)
		req.GasLimit = gas
		expectDisableGrantRefused(t, "gas", req)
	}
	for _, gas := range []uint64{MinCallGasLimit, MaxCallGasLimit} {
		req := validDisableGrantRequest(t)
		req.GasLimit = gas
		if _, _, err := startDisableGrant(t, req); err != nil {
			t.Errorf("gas %d: %v", gas, err)
		}
	}
}

func TestDisableGrantRefusesBadTerms(t *testing.T) {
	cases := map[string]func(*GrantTerms){
		"empty_asset":             func(g *GrantTerms) { g.Asset = "" },
		"asset_with_space":        func(g *GrantTerms) { g.Asset = "US DC" },
		"long_asset":              func(g *GrantTerms) { g.Asset = strings.Repeat("A", 17) },
		"zero_amount":             func(g *GrantTerms) { g.Amount = "0" },
		"leading_zero_amount":     func(g *GrantTerms) { g.Amount = "050000000" },
		"decimal_point_amount":    func(g *GrantTerms) { g.Amount = "50.5" },
		"empty_recipient":         func(g *GrantTerms) { g.Recipient = "" },
		"lowercase_recipient":     func(g *GrantTerms) { g.Recipient = strings.ToLower(testRecipientValid) },
		"zero_recipient":          func(g *GrantTerms) { g.Recipient = "0x0000000000000000000000000000000000000000" },
		"recipient_is_sender":     func(g *GrantTerms) { g.Recipient = testAddrValid },
		"decimals_over_77":        func(g *GrantTerms) { g.Decimals = 78 },
		"eth_without_18_decimals": func(g *GrantTerms) { g.Asset = "ETH" },
		"period_past_js_integer":  func(g *GrantTerms) { g.PeriodSeconds = 1 << 53 },
		"no_expiry":               func(g *GrantTerms) { g.ExpiresAt = 0 },
		"expiry_past_js_integer":  func(g *GrantTerms) { g.ExpiresAt = 1 << 53 },
	}
	for name, mutate := range cases {
		req := validDisableGrantRequest(t)
		mutate(&req.Terms)
		expectDisableGrantRefused(t, name, req)
	}

	// A total allowance has no period, and native ETH shows 18 decimals.
	req := validDisableGrantRequest(t)
	req.Terms = GrantTerms{Asset: "ETH", Amount: "1000000000000000000", Recipient: testRecipientValid, Decimals: 18, ExpiresAt: 1792592000}
	if _, _, err := startDisableGrant(t, req); err != nil {
		t.Errorf("native total allowance: %v", err)
	}
}

func TestDisableX402BudgetOpens(t *testing.T) {
	req := x402DisableGrantRequest(t, testAddrValid, core.Sepolia)
	op, opened, err := startDisableGrant(t, req)
	if err != nil || !opened || op.Kind != KindDisableGrant {
		t.Fatalf("start x402 budget revoke = %v, opened %v, %v", op.Kind, opened, err)
	}
}

func TestDisableX402BudgetRefusesInconsistentTerms(t *testing.T) {
	for name, mutate := range map[string]func(*GrantTerms){
		"recipient": func(g *GrantTerms) { g.Recipient = testRecipientValid },
		"native":    func(g *GrantTerms) { g.Asset, g.Decimals = "ETH", 18 },
		"no_period": func(g *GrantTerms) { g.PeriodSeconds = 0 },
		"period":    func(g *GrantTerms) { g.PeriodSeconds *= 2 },
		"amount":    func(g *GrantTerms) { g.Amount = "1000000" },
		"expiry":    func(g *GrantTerms) { g.ExpiresAt++ },
	} {
		req := x402DisableGrantRequest(t, testAddrValid, core.Sepolia)
		mutate(&req.Terms)
		expectDisableGrantRefused(t, name, req)
	}
}

func TestDisableGrantSessionAndResult(t *testing.T) {
	var openedURL string
	var got Result
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, url string) error { openedURL = url; return nil },
		OnResult: func(_ context.Context, res Result) error { got = res; return nil },
	})
	req := validDisableGrantRequest(t)
	wantData := "0x" + hex.EncodeToString(req.Data)
	op, err := b.StartDisableGrant(context.Background(), "com.google.Chrome", req)
	if err != nil {
		t.Fatalf("StartDisableGrant: %v", err)
	}
	if op.Kind != KindDisableGrant || op.TargetChainID != core.Sepolia {
		t.Fatalf("unexpected op: %+v", op)
	}
	// The request bytes are copied: a later change by the caller does not reach the page.
	req.Data[len(req.Data)-1] ^= 0xff

	boot := extractTokenFromURL(t, openedURL)
	sessRec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "", `{"token":"`+boot+`"}`)
	if sessRec.Code != http.StatusOK {
		t.Fatalf("/session = %d (%s)", sessRec.Code, sessRec.Body.String())
	}
	var sess sessionResponse
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	wantSession := sessionDisableGrant{
		From:     testAddrValid,
		To:       registry.FrameworkAddress(registry.DelegationManager).Checksum(),
		ValueHex: "0x0",
		DataHex:  wantData,
		GasHex:   "0x15f90",
		Delegate: testSessionValid,
		Terms:    validDisableGrantRequest(t).Terms,
	}
	if sess.Kind != KindDisableGrant || sess.DisableGrant == nil || *sess.DisableGrant != wantSession {
		t.Fatalf("session = %+v, want disableGrant %+v", sess, wantSession)
	}
	if sess.SignTx != nil || sess.SendBatch != nil || sess.RequestGrant != nil {
		t.Fatalf("session carries another kind's payload: %+v", sess)
	}

	badResults := map[string]string{
		"wrong_signer":       `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testRecipientValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `"}`,
		"wrong_chain":        `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0x7a69","txHash":"` + testTxHashHex + `"}`,
		"missing_tx_hash":    `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7"}`,
		"smuggled_batch_id":  `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `","batchCallId":"b1"}`,
		"atomic_unsupported": `{"operationId":"` + op.OperationID + `","status":"atomic_unsupported"}`,
		"unrecognized_chain": `{"operationId":"` + op.OperationID + `","status":"unrecognized_chain"}`,
		"txhash_on_rejected": `{"operationId":"` + op.OperationID + `","status":"rejected","txHash":"` + testTxHashHex + `"}`,
	}
	for name, body := range badResults {
		rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad result %s = %d (%s), want 400", name, rec.Code, rec.Body.String())
		}
	}

	okBody := `{"operationId":"` + op.OperationID + `","status":"ok","address":"` + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `","providerName":"MetaMask"}`
	rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, okBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid /result = %d (%s)", rec.Code, rec.Body.String())
	}
	if got.Kind != KindDisableGrant || got.Status != StatusOK || got.DisableGrant == nil || got.SignTx != nil ||
		got.DisableGrant.From.Checksum() != testAddrValid || got.DisableGrant.ChainID != core.Sepolia ||
		got.DisableGrant.TxHash[0] != 0xaa {
		t.Fatalf("unexpected result: %+v", got)
	}
}

func TestDisableGrantDelegationManagerMatchesRegistry(t *testing.T) {
	want := registry.FrameworkAddress(registry.DelegationManager).Checksum()
	if delegationManagerAddress != want {
		t.Fatalf("delegationManagerAddress = %s, want the registry DelegationManager %s", delegationManagerAddress, want)
	}
	raw, err := embeddedAssets.ReadFile("embedded/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `var DELEGATION_MANAGER = "`+want+`";`) {
		t.Fatalf("embedded/app.js does not hold the page copy of the DelegationManager %s", want)
	}
}
