package walletbridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

// signCallClock is the bridge clock of the typed call tests.
func signCallClock() time.Time { return testNow }

// sendCallsRequest batches the given cases, with the head decimals of all their tokens.
func sendCallsRequest(t *testing.T, cases ...signCallCase) SendCallsRequest {
	t.Helper()
	req := SendCallsRequest{
		From: testAddrValid, ChainID: core.Anvil, Targets: anvilTargets(t), Labels: newTestLabels(),
		CheckTargets: anyTarget, TokenDecimals: map[core.Address]uint8{},
	}
	for _, c := range cases {
		req.Calls = append(req.Calls, SignCallSpec{To: c.to, ValueWei: c.value, Data: bytes.Clone(c.data), Call: c.view})
		for a, d := range c.decimals() {
			req.TokenDecimals[a] = d
		}
	}
	return req
}

// approveCase is an approval of amount USDC to spender.
func approveCase(t *testing.T, spender, venue, amount string) signCallCase {
	t.Helper()
	c := signCallCaseNamed(t, "erc20_approve")
	c.data = callData(t, selApprove, addrWord(t, spender), uintWord(t, amount))
	c.view.Spender, c.view.Amount = spender, amount
	c.view.Venue, c.view.VenueContract = venue, spender
	if venue == "" {
		c.view.VenueContract = ""
	}
	return c
}

func assertSendCallsRefused(t *testing.T, name string, req SendCallsRequest) error {
	t.Helper()
	b, opened := newSignCallBridge(t)
	_, err := b.StartSendCalls(context.Background(), "com.google.Chrome", req)
	if !errors.Is(err, ErrInvalidSendCallsRequest) {
		t.Errorf("%s: err = %v, want ErrInvalidSendCallsRequest", name, err)
	}
	if *opened != "" || b.ActiveOperation() != nil {
		t.Errorf("%s: a refused batch opened the browser or left an active operation", name)
	}
	return err
}

func TestSendCallsRefusesBadPair(t *testing.T) {
	swap := signCallCaseNamed(t, "uniswap_v3_exact_in") // spends 100 USDC through the router
	deposit := signCallCaseNamed(t, "weth_deposit")
	for name, cases := range map[string][]signCallCase{
		"lone_approval":                {approveCase(t, testSwapRouter, "Uniswap v3", "100000000"), deposit},
		"approval_after_its_spend":     {swap, approveCase(t, testSwapRouter, "Uniswap v3", "100000000")},
		"spend_of_n_minus_1":           {approveCase(t, testSwapRouter, "Uniswap v3", "100000001"), swap},
		"spend_of_n_plus_1":            {approveCase(t, testSwapRouter, "Uniswap v3", "99999999"), swap},
		"two_approvals_then_a_spend":   {approveCase(t, testSwapRouter, "Uniswap v3", "100000000"), approveCase(t, testSwapRouter, "Uniswap v3", "100000000"), swap},
		"revoke_inside_a_batch":        {approveCase(t, testSwapRouter, "Uniswap v3", "0"), swap},
		"spend_through_another_router": {approveCase(t, testAavePool, "Aave v3", "100000000"), swap},
	} {
		err := assertSendCallsRefused(t, name, sendCallsRequest(t, cases...))
		if !errors.Is(err, decode.ErrApprovalPair) {
			t.Errorf("%s: err = %v, want ErrApprovalPair", name, err)
		}
	}

	b, opened := newSignCallBridge(t)
	op, err := b.StartSendCalls(context.Background(), "com.google.Chrome", sendCallsRequest(t, approveCase(t, testSwapRouter, "Uniswap v3", "100000000"), swap))
	if err != nil || op.Kind != KindSendCalls || *opened == "" {
		t.Fatalf("good pair: op %+v, err %v", op, err)
	}

	// An exact-output swap can leave part of MaxIn approved, so its pair ends with a revoke.
	exactOut := signCallCaseNamed(t, "uniswap_v3_exact_out") // spends at most 170 USDC through the router
	approveMax := approveCase(t, testSwapRouter, "Uniswap v3", "170000000")
	revoke := approveCase(t, testSwapRouter, "Uniswap v3", "0")
	for name, cases := range map[string][]signCallCase{
		"exact_output_without_its_revoke":       {approveMax, exactOut},
		"exact_output_revoking_another_spender": {approveMax, exactOut, approveCase(t, testAavePool, "Aave v3", "0")},
	} {
		if err := assertSendCallsRefused(t, name, sendCallsRequest(t, cases...)); !errors.Is(err, decode.ErrApprovalPair) {
			t.Errorf("%s: err = %v, want ErrApprovalPair", name, err)
		}
	}
	b, opened = newSignCallBridge(t)
	if op, err := b.StartSendCalls(context.Background(), "com.google.Chrome", sendCallsRequest(t, approveMax, exactOut, revoke)); err != nil || op.Kind != KindSendCalls || *opened == "" {
		t.Fatalf("exact-output pair with its revoke: op %+v, err %v", op, err)
	}
}

func TestSendCallsSessionAndResult(t *testing.T) {
	var opened string
	var got Result
	delivered := 0
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, url string) error { opened = url; return nil },
		OnResult: func(_ context.Context, res Result) error { got = res; delivered++; return nil },
		Clock:    signCallClock,
	})
	approve := approveCase(t, testSwapRouter, "Uniswap v3", "100000000")
	swap := signCallCaseNamed(t, "uniswap_v3_exact_in")
	req := sendCallsRequest(t, approve, swap)
	op, err := b.StartSendCalls(context.Background(), "com.google.Chrome", req)
	if err != nil {
		t.Fatalf("StartSendCalls: %v", err)
	}
	if op.Kind != KindSendCalls || op.TargetChainID != core.Anvil {
		t.Fatalf("op = %+v", op)
	}
	// The request bytes are copied: a later change by the caller does not reach the page.
	req.Calls[1].Data[len(req.Calls[1].Data)-1] ^= 0xff

	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "",
		`{"token":"`+extractTokenFromURL(t, opened)+`"}`)
	var sess sessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil || sess.SendCalls == nil {
		t.Fatalf("/session = %d %s", rec.Code, rec.Body.String())
	}
	want := sessionSendCalls{
		From: testAddrValid,
		Calls: []sessionTypedCall{
			{To: testUSDC, ValueHex: "0x0", DataHex: "0x" + hex.EncodeToString(approve.data), View: approve.view},
			{To: testSwapRouter, ValueHex: "0x0", DataHex: "0x" + hex.EncodeToString(swap.data), View: swap.view},
		},
		Roles:  map[string]string{testSwapRouter: "uniswap_v3_router", testWETH: "weth"},
		Tokens: map[string]uint8{testUSDC: 6, testWETH: 18},
	}
	if !reflect.DeepEqual(*sess.SendCalls, want) || sess.Kind != KindSendCalls || sess.SignCall != nil || sess.SendBatch != nil {
		t.Fatalf("session = %+v\nwant %+v", *sess.SendCalls, want)
	}

	head := `{"operationId":"` + op.OperationID + `","status":"ok","address":"`
	for name, body := range map[string]string{
		"wrong_signer":       head + testRecipientValid + `","chainIdHex":"0x7a69","batchCallId":"b1","txHash":"` + testTxHashHex + `"}`,
		"wrong_chain":        head + testAddrValid + `","chainIdHex":"0xaa36a7","batchCallId":"b1","txHash":"` + testTxHashHex + `"}`,
		"missing_batch_id":   head + testAddrValid + `","chainIdHex":"0x7a69","txHash":"` + testTxHashHex + `"}`,
		"missing_tx_hash":    head + testAddrValid + `","chainIdHex":"0x7a69","batchCallId":"b1"}`,
		"smuggled_grant":     head + testAddrValid + `","chainIdHex":"0x7a69","batchCallId":"b1","txHash":"` + testTxHashHex + `","rawGrantJson":{}}`,
		"unrecognized_chain": `{"operationId":"` + op.OperationID + `","status":"unrecognized_chain"}`,
	} {
		rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad result %s = %d (%s), want 400", name, rec.Code, rec.Body.String())
		}
	}
	if delivered != 0 {
		t.Fatalf("a refused result was delivered: %+v", got)
	}

	ok := head + testAddrValid + `","chainIdHex":"0x7a69","batchCallId":"0xbatch","txHash":"` + testTxHashHex + `","providerName":"MetaMask"}`
	if rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, ok); rec.Code != http.StatusOK {
		t.Fatalf("valid /result = %d (%s)", rec.Code, rec.Body.String())
	}
	if got.Kind != KindSendCalls || got.Status != StatusOK || got.SendBatch != nil || got.SendCalls == nil ||
		got.SendCalls.BatchCallID != "0xbatch" || got.SendCalls.From.Checksum() != testAddrValid || got.SendCalls.TxHash[0] != 0xaa {
		t.Fatalf("unexpected send_calls result: %+v", got)
	}
}

func TestSendCallsAcceptsAtomicUnsupported(t *testing.T) {
	var opened string
	var got Result
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, url string) error { opened = url; return nil },
		OnResult: func(_ context.Context, res Result) error { got = res; return nil },
		Clock:    signCallClock,
	})
	op, err := b.StartSendCalls(context.Background(), "com.google.Chrome",
		sendCallsRequest(t, approveCase(t, testSwapRouter, "Uniswap v3", "100000000"), signCallCaseNamed(t, "uniswap_v3_exact_in")))
	if err != nil {
		t.Fatal(err)
	}
	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "",
		`{"token":"`+extractTokenFromURL(t, opened)+`"}`)
	var sess sessionResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sess)
	body := `{"operationId":"` + op.OperationID + `","status":"atomic_unsupported","providerName":"MetaMask","errorCode":"atomic_unsupported"}`
	if rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", sess.SessionToken, body); rec.Code != http.StatusOK {
		t.Fatalf("atomic_unsupported /result = %d (%s)", rec.Code, rec.Body.String())
	}
	if got.Kind != KindSendCalls || got.Status != StatusAtomicUnsupported || got.SendCalls != nil {
		t.Fatalf("result = %+v, want a send_calls atomic_unsupported with no batch", got)
	}
}

func TestSendCallsRefusesBadBatch(t *testing.T) {
	approve := approveCase(t, testSwapRouter, "Uniswap v3", "100000000")
	swap := signCallCaseNamed(t, "uniswap_v3_exact_in")
	deposit := signCallCaseNamed(t, "weth_deposit")
	good := func() SendCallsRequest { return sendCallsRequest(t, approve, swap) }

	assertSendCallsRefused(t, "one call", sendCallsRequest(t, deposit))
	eleven := []signCallCase{}
	for range MaxBatchCalls + 1 {
		eleven = append(eleven, deposit)
	}
	assertSendCallsRefused(t, "eleven calls", sendCallsRequest(t, eleven...))

	for name, mutate := range map[string]func(*SendCallsRequest){
		"mainnet":         func(r *SendCallsRequest) { r.ChainID = core.Mainnet },
		"lowercase_from":  func(r *SendCallsRequest) { r.From = testAddrLower },
		"no_targets":      func(r *SendCallsRequest) { r.Targets = nil },
		"no_target_check": func(r *SendCallsRequest) { r.CheckTargets = nil },
		"no_labels":       func(r *SendCallsRequest) { r.Labels = nil },
		"failing_target_check": func(r *SendCallsRequest) {
			r.CheckTargets = func(decode.DefiCall) error { return decode.ErrForeignTarget }
		},
		"view_mismatch":    func(r *SendCallsRequest) { r.Calls[1].Call.MinOut = "1" },
		"lowercase_target": func(r *SendCallsRequest) { r.Calls[0].To = strings.ToLower(r.Calls[0].To) },
		"unknown_selector": func(r *SendCallsRequest) {
			r.Calls[1].Data = append([]byte{0xa9, 0x05, 0x9c, 0xbb}, r.Calls[1].Data[4:]...)
		},
		"decimals_missing": func(r *SendCallsRequest) { delete(r.TokenDecimals, mustParse(t, testWETH)) },
		"decimals_extra":   func(r *SendCallsRequest) { r.TokenDecimals[mustParse(t, testDAI)] = 18 },
		"decimals_wrong":   func(r *SendCallsRequest) { r.TokenDecimals[mustParse(t, testUSDC)] = 18 },
		"no_decimals":      func(r *SendCallsRequest) { r.TokenDecimals = nil },
	} {
		req := good()
		mutate(&req)
		assertSendCallsRefused(t, name, req)
	}

	// A swap to another account fails in a batch as it does alone.
	foreign := signCallCases(t, testRecipientValid)
	for _, c := range foreign {
		if c.name == "aave_supply" {
			if err := assertSendCallsRefused(t, "foreign supply", sendCallsRequest(t, approveCase(t, testAavePool, "Aave v3", "500000000"), c)); !errors.Is(err, decode.ErrForeignProceeds) {
				t.Errorf("foreign supply: err = %v, want ErrForeignProceeds", err)
			}
		}
	}

	// The caller's check sees each call that Go decoded, in order.
	var seen []decode.DefiKind
	req := good()
	req.CheckTargets = func(c decode.DefiCall) error { seen = append(seen, c.Kind); return nil }
	b, _ := newSignCallBridge(t)
	if _, err := b.StartSendCalls(context.Background(), "com.google.Chrome", req); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(seen, []decode.DefiKind{decode.KindERC20Approve, decode.KindUniswapV3ExactIn}) {
		t.Fatalf("target check saw %v", seen)
	}
}

// An upgrade batch carries only calls that move nothing: each goes to the signer's own
// account with no value and no data. Any value, data, other target or mixed kind is refused.
func TestUpgradeBatchMovesNothing(t *testing.T) {
	from := core.Address{0x90, 19: 0x06}
	if _, payload, err := validateSendBatchRequest(SendBatchRequest{From: from.Checksum(), ChainID: core.Sepolia, Calls: UpgradeCalls(from)}); err != nil || len(payload.Calls) != MinBatchCalls {
		t.Fatalf("upgrade batch refused: %v", err)
	}
	other := core.Address{0x11, 19: 0x11}
	for name, edit := range map[string]func([]BatchCallSpec){
		"value":     func(c []BatchCallSpec) { c[0].ValueWei = core.UnitsFromUint64(1) },
		"data":      func(c []BatchCallSpec) { c[1].Data = []byte{0xde, 0xad, 0xbe, 0xef} },
		"target":    func(c []BatchCallSpec) { c[0].To = other.Checksum() },
		"recipient": func(c []BatchCallSpec) { c[0].Summary.Recipient = other.Checksum() },
		"amount":    func(c []BatchCallSpec) { c[0].Summary.Amount = "1" },
		"mixed": func(c []BatchCallSpec) {
			c[1] = BatchCallSpec{To: other.Checksum(), ValueWei: core.UnitsFromUint64(1), Summary: CallSummary{Kind: "eth", Asset: "ETH", Recipient: other.Checksum(), Amount: "1", Decimals: 18}}
		},
	} {
		calls := UpgradeCalls(from)
		edit(calls)
		if _, _, err := validateSendBatchRequest(SendBatchRequest{From: from.Checksum(), ChainID: core.Sepolia, Calls: calls}); err == nil {
			t.Errorf("%s: an upgrade batch that moves something was accepted", name)
		}
	}
}
