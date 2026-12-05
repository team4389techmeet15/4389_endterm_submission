package walletbridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"

	"golang.org/x/crypto/sha3"
)

// Contracts of the Anvil registry (a mainnet copy), from internal/chain/registry.
const (
	testWETH        = "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"
	testUSDC        = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
	testDAI         = "0x6B175474E89094C44Da98b954EedeAC495271d0F"
	testStETH       = "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84"
	testWstETH      = "0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0"
	testSwapRouter  = "0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45"
	testV2Router    = "0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"
	testAavePool    = "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
	testDepositPool = "0xCE15294273CFb9D9b628F4D61636623decDF4fdC"

	selApprove         = "095ea7b3"
	selWETHDeposit     = "d0e30db0"
	selWETHWithdraw    = "2e1a7d4d"
	selMulticall       = "5ae401dc"
	selExactIn         = "04e45aaf"
	selExactOut        = "5023b4df"
	selV2ETHForTokens  = "7ff36ab5"
	selV2TokensForETH  = "18cbafe5"
	selAaveSupply      = "617ba037"
	selAaveWithdraw    = "69328dec"
	selAaveBorrow      = "a415bcad"
	selAaveRepay       = "573ade81"
	selLidoSubmit      = "a1903eab"
	selWstETHWrap      = "ea598cb0"
	testDeadline       = 1790000600
	testGasLimit       = 150_000
	testGasHex         = "0x249f0"
	testSwapStructSign = "((address,address,uint24,address,uint256,uint256,uint160))"
)

// testNow is the bridge clock of these tests: ten minutes before testDeadline.
var testNow = time.Unix(testDeadline-600, 0)

type signCallCase struct {
	name    string
	to      string
	value   core.Wei
	data    []byte
	view    CallView
	targets decode.Targets
	// tokens are the tokens of the call: its token fields and a target that is a token.
	tokens []string
	// beneficiary reports that the kind names an account that receives the proceeds.
	beneficiary bool
}

// testDecimals are the decimals of the test tokens, as decimals() reads them at the head.
var testDecimals = map[string]uint8{testUSDC: 6, testWETH: 18, testDAI: 18, testStETH: 18, testWstETH: 18}

func (c signCallCase) decimals() map[core.Address]uint8 {
	out := map[core.Address]uint8{}
	for _, raw := range c.tokens {
		a, _ := core.ParseAddress(raw)
		out[a] = testDecimals[raw]
	}
	return out
}

func (c signCallCase) request(from string) SignCallRequest {
	return SignCallRequest{
		From: from, To: c.to, ChainID: core.Anvil, ValueWei: c.value, Data: c.data, Call: c.view,
		Targets: c.targets, GasLimit: testGasLimit, TokenDecimals: c.decimals(),
		CheckTargets: anyTarget, Labels: newTestLabels(),
	}
}

// anyTarget accepts every decoded call. The registry check itself is tested in
// internal/chain/decode. Here it stands for a caller whose registry lists the test contracts.
func anyTarget(decode.DefiCall) error { return nil }

// anvilTargets are the roles and tokens of the pinned Anvil registries.
func anvilTargets(t *testing.T) decode.Targets {
	t.Helper()
	tokens, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	return decode.NewTargets(protocols, tokens)
}

// testLabels is a registry display lookup keyed by checksummed address.
type testLabels struct {
	tokens    map[string]TokenLabel
	protocols map[string]string
}

func (l testLabels) Token(a core.Address) (TokenLabel, bool) {
	label, ok := l.tokens[a.Checksum()]
	return label, ok
}

func (l testLabels) Protocol(a core.Address) (string, bool) {
	name, ok := l.protocols[a.Checksum()]
	return name, ok
}

// newTestLabels lists the test contracts with the entries of the Anvil registry.
func newTestLabels() testLabels {
	return testLabels{
		tokens: map[string]TokenLabel{
			testUSDC: {"USDC", 6}, testWETH: {"WETH", 18}, testDAI: {"DAI", 18},
			testStETH: {"stETH", 18}, testWstETH: {"wstETH", 18},
		},
		protocols: map[string]string{
			testSwapRouter: "Uniswap v3", testV2Router: "Uniswap v2", testAavePool: "Aave v3", testWstETH: "Lido wstETH",
		},
	}
}

func addrWord(t *testing.T, raw string) []byte {
	t.Helper()
	addr, err := core.ParseAddress(raw)
	if err != nil {
		t.Fatal(err)
	}
	word := make([]byte, 32)
	copy(word[12:], addr[:])
	return word
}

func uintWord(t *testing.T, decimal string) []byte {
	t.Helper()
	n, ok := new(big.Int).SetString(decimal, 10)
	if !ok || n.Sign() < 0 || n.BitLen() > 256 {
		t.Fatalf("bad uint256 %q", decimal)
	}
	return n.FillBytes(make([]byte, 32))
}

func maxWord() []byte {
	return bytes.Repeat([]byte{0xff}, 32)
}

func callData(t *testing.T, selector string, words ...[]byte) []byte {
	t.Helper()
	data, err := hex.DecodeString(selector)
	if err != nil || len(data) != 4 {
		t.Fatalf("bad selector %q", selector)
	}
	for _, w := range words {
		data = append(data, w...)
	}
	return data
}

// multicallData is SwapRouter02 multicall(deadline, [inner]) with one static
// single-pool swap: canonical offsets, and the inner call padded to a whole word.
func multicallData(t *testing.T, deadline []byte, inner []byte) []byte {
	t.Helper()
	padded := append(bytes.Clone(inner), make([]byte, (32-len(inner)%32)%32)...)
	return callData(t, selMulticall, deadline, uintWord(t, "64"), uintWord(t, "1"), uintWord(t, "32"),
		uintWord(t, strconv.Itoa(len(inner))), padded)
}

func mustWei(t *testing.T, decimal string) core.Wei {
	t.Helper()
	wei, err := core.ParseWei(decimal)
	if err != nil {
		t.Fatal(err)
	}
	return wei
}

// signCallCases builds one canonical call of every kind by hand, with owner as
// the account every beneficiary field names.
func signCallCases(t *testing.T, owner string) []signCallCase {
	t.Helper()
	usdc := TokenView{Address: testUSDC, Symbol: "USDC", Decimals: 6}
	weth := TokenView{Address: testWETH, Symbol: "WETH", Decimals: 18}
	steth := TokenView{Address: testStETH, Symbol: "stETH", Decimals: 18}
	deadline := uintWord(t, strconv.Itoa(testDeadline))
	zero := uintWord(t, "0")
	variableRate := uintWord(t, "2")
	cases := []signCallCase{
		{
			name: "erc20_approve", to: testUSDC, tokens: []string{testUSDC},
			data: callData(t, selApprove, addrWord(t, testSwapRouter), uintWord(t, "100000000")),
			view: CallView{Kind: "erc20_approve", Venue: "Uniswap v3", VenueContract: testSwapRouter, Token: usdc, Spender: testSwapRouter, Amount: "100000000"},
		},
		{
			name: "erc20_approve_revoke", to: testUSDC, tokens: []string{testUSDC},
			data: callData(t, selApprove, addrWord(t, testAavePool), zero),
			view: CallView{Kind: "erc20_approve", Venue: "Aave v3", VenueContract: testAavePool, Token: usdc, Spender: testAavePool, Amount: "0"},
		},
		{
			name: "erc20_approve_revoke_unlisted", to: testUSDC, tokens: []string{testUSDC},
			data: callData(t, selApprove, addrWord(t, testRecipientValid), zero),
			view: CallView{Kind: "erc20_approve", Token: usdc, Spender: testRecipientValid, Amount: "0"},
		},
		{
			name: "weth_deposit", to: testWETH, value: mustWei(t, "500000000000000000"), tokens: []string{testWETH},
			data: callData(t, selWETHDeposit),
			view: CallView{Kind: "weth_deposit", Amount: "500000000000000000"},
		},
		{
			name: "weth_withdraw", to: testWETH, tokens: []string{testWETH},
			data: callData(t, selWETHWithdraw, uintWord(t, "250000000000000000")),
			view: CallView{Kind: "weth_withdraw", Amount: "250000000000000000"},
		},
		{
			name: "uniswap_v3_exact_in", to: testSwapRouter, beneficiary: true, tokens: []string{testUSDC, testWETH},
			data: multicallData(t, deadline, callData(t, selExactIn, addrWord(t, testUSDC), addrWord(t, testWETH), uintWord(t, "500"),
				addrWord(t, owner), uintWord(t, "100000000"), uintWord(t, "31200000000000000"), zero)),
			view: CallView{
				Kind: "uniswap_v3_exact_in", Venue: "Uniswap v3", VenueContract: testSwapRouter, TokenIn: usdc, TokenOut: weth, Fee: 500,
				Recipient: owner, Deadline: testDeadline, AmountIn: "100000000", MinOut: "31200000000000000",
			},
		},
		{
			name: "uniswap_v3_exact_out", to: testSwapRouter, beneficiary: true, tokens: []string{testUSDC, testWETH},
			data: multicallData(t, deadline, callData(t, selExactOut, addrWord(t, testUSDC), addrWord(t, testWETH), uintWord(t, "3000"),
				addrWord(t, owner), uintWord(t, "50000000000000000"), uintWord(t, "170000000"), zero)),
			view: CallView{
				Kind: "uniswap_v3_exact_out", Venue: "Uniswap v3", VenueContract: testSwapRouter, TokenIn: usdc, TokenOut: weth, Fee: 3000,
				Recipient: owner, Deadline: testDeadline, AmountOut: "50000000000000000", MaxIn: "170000000",
			},
		},
		{
			name: "uniswap_v2_eth_for_tokens", to: testV2Router, value: mustWei(t, "500000000000000000"), beneficiary: true,
			tokens: []string{testWETH, testUSDC},
			data: callData(t, selV2ETHForTokens, uintWord(t, "1500000000"), uintWord(t, "128"), addrWord(t, owner), deadline,
				uintWord(t, "2"), addrWord(t, testWETH), addrWord(t, testUSDC)),
			view: CallView{
				Kind: "uniswap_v2_eth_for_tokens", Venue: "Uniswap v2", VenueContract: testV2Router, TokenIn: weth, TokenOut: usdc,
				Recipient: owner, Deadline: testDeadline, AmountIn: "500000000000000000", MinOut: "1500000000",
			},
		},
		{
			name: "uniswap_v2_tokens_for_eth", to: testV2Router, beneficiary: true, tokens: []string{testUSDC, testWETH},
			data: callData(t, selV2TokensForETH, uintWord(t, "1500000000"), uintWord(t, "490000000000000000"), uintWord(t, "160"),
				addrWord(t, owner), deadline, uintWord(t, "2"), addrWord(t, testUSDC), addrWord(t, testWETH)),
			view: CallView{
				Kind: "uniswap_v2_tokens_for_eth", Venue: "Uniswap v2", VenueContract: testV2Router, TokenIn: usdc, TokenOut: weth,
				Recipient: owner, Deadline: testDeadline, AmountIn: "1500000000", MinOut: "490000000000000000",
			},
		},
		{
			name: "aave_supply", to: testAavePool, beneficiary: true, tokens: []string{testUSDC},
			data: callData(t, selAaveSupply, addrWord(t, testUSDC), uintWord(t, "500000000"), addrWord(t, owner), zero),
			view: CallView{Kind: "aave_supply", Venue: "Aave v3", VenueContract: testAavePool, Token: usdc, Amount: "500000000", OnBehalfOf: owner},
		},
		{
			name: "aave_withdraw", to: testAavePool, beneficiary: true, tokens: []string{testUSDC},
			data: callData(t, selAaveWithdraw, addrWord(t, testUSDC), uintWord(t, "250000000"), addrWord(t, owner)),
			view: CallView{Kind: "aave_withdraw", Venue: "Aave v3", VenueContract: testAavePool, Token: usdc, Amount: "250000000", Recipient: owner},
		},
		{
			name: "aave_withdraw_max", to: testAavePool, beneficiary: true, tokens: []string{testUSDC},
			data: callData(t, selAaveWithdraw, addrWord(t, testUSDC), maxWord(), addrWord(t, owner)),
			view: CallView{Kind: "aave_withdraw", Venue: "Aave v3", VenueContract: testAavePool, Token: usdc, Max: true, Recipient: owner},
		},
		{
			name: "aave_borrow", to: testAavePool, beneficiary: true, tokens: []string{testWETH},
			data: callData(t, selAaveBorrow, addrWord(t, testWETH), uintWord(t, "10000000000000000"), variableRate, zero, addrWord(t, owner)),
			view: CallView{Kind: "aave_borrow", Venue: "Aave v3", VenueContract: testAavePool, Token: weth, Amount: "10000000000000000", OnBehalfOf: owner},
		},
		{
			name: "aave_repay", to: testAavePool, beneficiary: true, tokens: []string{testWETH},
			data: callData(t, selAaveRepay, addrWord(t, testWETH), uintWord(t, "10000000000000000"), variableRate, addrWord(t, owner)),
			view: CallView{Kind: "aave_repay", Venue: "Aave v3", VenueContract: testAavePool, Token: weth, Amount: "10000000000000000", OnBehalfOf: owner},
		},
		{
			name: "aave_repay_max", to: testAavePool, beneficiary: true, tokens: []string{testWETH},
			data: callData(t, selAaveRepay, addrWord(t, testWETH), maxWord(), variableRate, addrWord(t, owner)),
			view: CallView{Kind: "aave_repay", Venue: "Aave v3", VenueContract: testAavePool, Token: weth, Max: true, OnBehalfOf: owner},
		},
		{
			name: "lido_submit", to: testStETH, value: mustWei(t, "1000000000000000000"), tokens: []string{testStETH},
			data: callData(t, selLidoSubmit, zero),
			view: CallView{Kind: "lido_submit", Amount: "1000000000000000000"},
		},
		{
			name: "lido_stake_wrap", to: testWstETH, value: mustWei(t, "1000000000000000000"), tokens: []string{testWstETH},
			view: CallView{Kind: "lido_stake_wrap", Amount: "1000000000000000000"},
		},
		{
			name: "wsteth_wrap", to: testWstETH, tokens: []string{testStETH, testWstETH},
			data: callData(t, selWstETHWrap, uintWord(t, "2000000000000000000")),
			view: CallView{Kind: "wsteth_wrap", Token: steth, Amount: "2000000000000000000"},
		},
		{
			name: "rocketpool_deposit", to: testDepositPool, value: mustWei(t, "1000000000000000000"),
			data: callData(t, selWETHDeposit),
			view: CallView{Kind: "rocketpool_deposit", Amount: "1000000000000000000"},
		},
	}
	targets := anvilTargets(t)
	for i := range cases {
		cases[i].view.Target = cases[i].to
		cases[i].targets = targets
	}
	return cases
}

func signCallCaseNamed(t *testing.T, name string) signCallCase {
	t.Helper()
	for _, tc := range signCallCases(t, testAddrValid) {
		if tc.name == name {
			return tc
		}
	}
	t.Fatalf("no case %q", name)
	return signCallCase{}
}

// newSignCallBridge returns a bridge that records whether a browser was opened.
func newSignCallBridge(t *testing.T) (*Bridge, *string) {
	t.Helper()
	opened := new(string)
	return newTestInProcessBridge(t, Config{
		OpenURL: func(_ context.Context, _, url string) error { *opened = url; return nil },
		Clock:   func() time.Time { return testNow },
	}), opened
}

// assertSignCallRefused requires a typed refusal before any browser opens.
func assertSignCallRefused(t *testing.T, name string, req SignCallRequest) error {
	t.Helper()
	b, opened := newSignCallBridge(t)
	_, err := b.StartSignCall(context.Background(), "com.google.Chrome", req)
	if !errors.Is(err, ErrInvalidSignCallRequest) {
		t.Errorf("%s: err = %v, want ErrInvalidSignCallRequest", name, err)
	}
	if *opened != "" || b.ActiveOperation() != nil {
		t.Errorf("%s: a refused call opened the browser or left an active operation", name)
	}
	return err
}

// signCallSession starts a sign_call and returns the session the page receives.
func signCallSession(t *testing.T, b *Bridge, opened *string, req SignCallRequest) (Operation, sessionResponse) {
	t.Helper()
	op, err := b.StartSignCall(context.Background(), "com.google.Chrome", req)
	if err != nil {
		t.Fatalf("StartSignCall: %v", err)
	}
	rec := doHandlerReq(b, http.MethodPost, "/session", ExpectedHost, ExpectedOrigin, "application/json", "",
		`{"token":"`+extractTokenFromURL(t, *opened)+`"}`)
	var sess sessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil || sess.SignCall == nil {
		t.Fatalf("/session = %d %s", rec.Code, rec.Body.String())
	}
	return op, sess
}

func mustParse(t *testing.T, raw string) core.Address {
	t.Helper()
	addr, err := core.ParseAddress(raw)
	if err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestStartSignCallAcceptsEachKindAndServesItsSession(t *testing.T) {
	roles := map[string]string{
		testWETH: "weth", testSwapRouter: "uniswap_v3_router", testV2Router: "uniswap_v2_router", testAavePool: "aave_pool",
		testStETH: "steth", testWstETH: "wsteth", testDepositPool: "rocket_deposit_pool",
	}
	for _, tc := range signCallCases(t, testAddrValid) {
		b, opened := newSignCallBridge(t)
		op, sess := signCallSession(t, b, opened, tc.request(testAddrValid))
		if op.Kind != KindSignCall || op.TargetChainID != core.Anvil {
			t.Fatalf("%s: op = %+v", tc.name, op)
		}
		// GET / must never leak the call.
		page := doHandlerReq(b, http.MethodGet, "/", ExpectedHost, "", "", "", "").Body.String()
		if strings.Contains(page, tc.to) || (len(tc.data) > 0 && strings.Contains(page, hex.EncodeToString(tc.data))) {
			t.Fatalf("%s: GET / leaked signing parameters", tc.name)
		}
		wantRoles := map[string]string{}
		for _, a := range []string{tc.to, tc.view.Token.Address, tc.view.TokenIn.Address, tc.view.TokenOut.Address, tc.view.Spender} {
			if role, ok := roles[a]; ok {
				wantRoles[a] = role
			}
		}
		wantTokens := map[string]uint8{}
		for _, a := range tc.tokens {
			wantTokens[a] = testDecimals[a]
		}
		got := *sess.SignCall
		if got.From != testAddrValid || got.To != tc.to || got.ValueHex != "0x"+tc.value.BigInt().Text(16) ||
			got.DataHex != "0x"+hex.EncodeToString(tc.data) || got.GasHex != testGasHex || got.View != tc.view ||
			!reflect.DeepEqual(got.Roles, wantRoles) || !reflect.DeepEqual(got.Tokens, wantTokens) {
			t.Errorf("%s: session = %+v\nwant view %+v roles %v tokens %v", tc.name, got, tc.view, wantRoles, wantTokens)
		}
		if sess.Kind != KindSignCall || sess.TargetChainHex != "0x7a69" || sess.SignTx != nil || sess.DisableGrant != nil {
			t.Errorf("%s: session envelope = %+v", tc.name, sess)
		}

		// The view a caller derives from its own decode is the view the bridge accepts.
		decoded, err := decode.DecodeCall(chain.Payload{
			ChainID: core.Anvil, From: mustParse(t, testAddrValid), To: mustParse(t, tc.to), Value: tc.value, Data: tc.data,
		}, tc.targets)
		if err != nil || TypedCallView(decoded) != typedFields(tc.view) {
			t.Errorf("%s: TypedCallView = %+v (err %v), want %+v", tc.name, TypedCallView(decoded), err, typedFields(tc.view))
		}
	}
}

// The page parses this JSON, so its key names, omissions, and string forms are pinned.
func TestSignCallSessionJSONShape(t *testing.T) {
	want := map[string]string{
		"weth_deposit": `{"from":"0x52908400098527886E0F7030069857D2E4169EE7","to":"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2",` +
			`"valueHex":"0x6f05b59d3b20000","dataHex":"0xd0e30db0","gasHex":"0x249f0",` +
			`"view":{"kind":"weth_deposit","target":"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2","amount":"500000000000000000"},` +
			`"roles":{"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2":"weth"},` +
			`"tokens":{"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2":18}}`,
		"erc20_approve_revoke_unlisted": `{"from":"0x52908400098527886E0F7030069857D2E4169EE7","to":"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48","valueHex":"0x0",` +
			`"dataHex":"0x095ea7b3` +
			`0000000000000000000000003c44cdddb6a900fa2b585dd299e03d12fa4293bc` +
			`0000000000000000000000000000000000000000000000000000000000000000","gasHex":"0x249f0",` +
			`"view":{"kind":"erc20_approve","target":"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48",` +
			`"token":{"address":"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48","symbol":"USDC","decimals":6},` +
			`"spender":"0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC","amount":"0"},` +
			`"roles":{},"tokens":{"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48":6}}`,
		"aave_repay_max": `{"from":"0x52908400098527886E0F7030069857D2E4169EE7","to":"0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2","valueHex":"0x0",` +
			`"dataHex":"0x573ade81` +
			`000000000000000000000000c02aaa39b223fe8d0a0e5c4f27ead9083c756cc2` +
			`ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff` +
			`0000000000000000000000000000000000000000000000000000000000000002` +
			`00000000000000000000000052908400098527886e0f7030069857d2e4169ee7","gasHex":"0x249f0",` +
			`"view":{"kind":"aave_repay","target":"0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2","venue":"Aave v3",` +
			`"venueContract":"0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2",` +
			`"token":{"address":"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2","symbol":"WETH","decimals":18},` +
			`"onBehalfOf":"0x52908400098527886E0F7030069857D2E4169EE7","max":true},` +
			`"roles":{"0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2":"aave_pool","0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2":"weth"},` +
			`"tokens":{"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2":18}}`,
	}
	seen := 0
	for _, tc := range signCallCases(t, testAddrValid) {
		wantJSON, ok := want[tc.name]
		if !ok {
			continue
		}
		seen++
		_, session, err := validateSignCallRequest(tc.request(testAddrValid), testNow)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got, err := json.Marshal(session)
		if err != nil || string(got) != wantJSON {
			t.Errorf("%s: session JSON (err %v)\n got %s\nwant %s", tc.name, err, got, wantJSON)
		}
	}
	if seen != len(want) {
		t.Fatalf("pinned %d of %d session shapes", seen, len(want))
	}
}

// The page pins every DeFi contract of each chain with its role (PINNED_ROLES in
// web/src/defi.ts) and refuses a role table that names anything else, so its copy must
// be exactly the registry's.
func TestPagePinsEveryProtocolRole(t *testing.T) {
	raw, err := embeddedAssets.ReadFile("embedded/app.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`var PINNED_ROLES = (\{[\s\S]*?\n\s*\});`).FindSubmatch(raw)
	var page map[string]map[string]string
	if m == nil || json.Unmarshal(m[1], &page) != nil {
		t.Fatal("embedded/app.js holds no PINNED_ROLES object in JSON form")
	}
	want := map[string]map[string]string{}
	for _, chainID := range []core.ChainID{core.Anvil, core.Sepolia} {
		p, err := registry.LoadProtocols(chainID)
		if err != nil {
			t.Fatal(err)
		}
		// Every address the protocol list pins; Role keeps the ones with a role.
		pinned := []core.Address{p.WETH, p.ENSUniversalResolver}
		if p.UniswapV3 != nil {
			pinned = append(pinned, p.UniswapV3.Router02, p.UniswapV3.QuoterV2, p.UniswapV3.Factory, p.UniswapV3.PositionManager)
			for _, pool := range p.UniswapV3.Pools {
				pinned = append(pinned, pool.Address)
			}
		}
		if p.UniswapV2 != nil {
			pinned = append(pinned, p.UniswapV2.Router02, p.UniswapV2.Factory)
		}
		if p.Aave != nil {
			pinned = append(pinned, p.Aave.Pool)
		}
		if p.Lido != nil {
			pinned = append(pinned, p.Lido.StETH, p.Lido.WstETH)
		}
		if p.RocketPool != nil {
			pinned = append(pinned, p.RocketPool.Storage, p.RocketPool.DepositPool, p.RocketPool.RETH)
		}
		if p.Lighter != nil {
			pinned = append(pinned, p.Lighter.Messaging)
		}
		if p.Flash != nil {
			pinned = append(pinned, p.Flash.BalancerVault, p.Flash.BalancerFeesCollector, p.Flash.Create2Deployer)
		}
		if b := p.Bridges; b != nil {
			pinned = append(pinned, b.BaseSepolia.StandardBridge, b.BaseSepolia.Portal, b.BaseSepolia.Messenger,
				b.OPSepolia.StandardBridge, b.OPSepolia.Portal, b.OPSepolia.Messenger, b.ArbitrumSepolia.Inbox, b.ArbitrumSepolia.Bridge)
		}
		if p.CCTP != nil {
			pinned = append(pinned, p.CCTP.TokenMessenger)
		}
		roles := map[string]string{}
		for _, a := range pinned {
			if role, ok := p.Role(a); ok {
				roles[strings.ToLower(a.Checksum())] = string(role)
			}
		}
		want[strconv.FormatUint(uint64(chainID), 10)] = roles
	}
	if !reflect.DeepEqual(page, want) {
		t.Fatalf("page PINNED_ROLES = %v\nwant the registry roles %v", page, want)
	}
}

// A step of calls sent one at a time reaches the page with its place, and a call that
// stands alone carries no step.
func TestSignCallStepReachesThePage(t *testing.T) {
	tc := signCallCaseNamed(t, "erc20_approve")
	req := tc.request(testAddrValid)
	req.Step = SignCallStep{Index: 1, Count: 2}
	b, opened := newSignCallBridge(t)
	_, sess := signCallSession(t, b, opened, req)
	if sess.SignCall.Step == nil || *sess.SignCall.Step != (SignCallStep{Index: 1, Count: 2}) {
		t.Fatalf("session step = %+v, want step 1 of 2", sess.SignCall.Step)
	}
	raw, err := json.Marshal(sess.SignCall)
	if err != nil || !strings.HasSuffix(string(raw), `,"step":{"index":1,"count":2}}`) {
		t.Fatalf("session JSON = %s (err %v)", raw, err)
	}
	_, alone, err := validateSignCallRequest(tc.request(testAddrValid), testNow)
	if err != nil || alone.Step != nil {
		t.Fatalf("a call that stands alone: step %+v (err %v)", alone.Step, err)
	}
	for _, bad := range []SignCallStep{{0, 2}, {3, 2}, {-1, 2}, {1, 1}, {1, MaxBatchCalls + 1}, {1, 0}} {
		r := tc.request(testAddrValid)
		r.Step = bad
		assertSignCallRefused(t, "step "+strconv.Itoa(bad.Index)+" of "+strconv.Itoa(bad.Count), r)
	}
}

func TestSignCallRefusesForeignProceeds(t *testing.T) {
	// A SwapRouter02 swap whose recipient is another account fails in Go, whatever the view says.
	foreign := signCallCases(t, testRecipientValid)
	for _, tc := range foreign {
		if !tc.beneficiary {
			continue
		}
		err := assertSignCallRefused(t, tc.name+" paying another account", tc.request(testAddrValid))
		if strings.HasPrefix(tc.name, "aave_") && !errors.Is(err, decode.ErrForeignProceeds) {
			t.Errorf("%s: err = %v, want ErrForeignProceeds", tc.name, err)
		}
		// The same call is accepted when its beneficiary is the sender.
		b, _ := newSignCallBridge(t)
		if _, err := b.StartSignCall(context.Background(), "com.google.Chrome", tc.request(testRecipientValid)); err != nil {
			t.Errorf("%s from its own beneficiary: %v", tc.name, err)
		}
	}
	// The plan's case: a SwapRouter02 exact-input swap to another recipient, with a view to match.
	swap := signCallCaseNamed(t, "uniswap_v3_exact_in")
	req := swap.request(testAddrValid)
	req.Data = bytes.Clone(swap.data)
	copy(req.Data[4+5*32+4+3*32:], addrWord(t, testRecipientValid))
	req.Call.Recipient = testRecipientValid
	if err := assertSignCallRefused(t, "swap to another recipient", req); !errors.Is(err, decode.ErrMalformed) {
		t.Errorf("swap to another recipient: err = %v, want the decoder's refusal", err)
	}
}

func TestSignCallRequiresGasHint(t *testing.T) {
	for _, gas := range []uint64{0, MinCallGasLimit - 1, MaxCallGasLimit + 1, 1 << 25} {
		req := signCallCaseNamed(t, "aave_supply").request(testAddrValid)
		req.GasLimit = gas
		assertSignCallRefused(t, "gas "+strconv.FormatUint(gas, 10), req)
	}
	for gas, hex := range map[uint64]string{MinCallGasLimit: "0x5208", MaxCallGasLimit: "0x1000000"} {
		req := signCallCaseNamed(t, "aave_supply").request(testAddrValid)
		req.GasLimit = gas
		_, session, err := validateSignCallRequest(req, testNow)
		if err != nil || session.GasHex != hex {
			t.Errorf("gas %d: session gas %v, err %v, want %s", gas, session, err, hex)
		}
	}
}

func TestSignCallDecimalsMismatch(t *testing.T) {
	usdc, weth := mustParse(t, testUSDC), mustParse(t, testWETH)
	for name, c := range map[string]struct {
		of     string
		mutate func(map[core.Address]uint8)
	}{
		"usdc_with_18_decimals": {"aave_supply", func(m map[core.Address]uint8) { m[usdc] = 18 }},
		"weth_out_with_6":       {"uniswap_v3_exact_in", func(m map[core.Address]uint8) { m[weth] = 6 }},
		"wrap_target_with_17":   {"weth_deposit", func(m map[core.Address]uint8) { m[weth] = 17 }},
		"token_missing":         {"uniswap_v3_exact_out", func(m map[core.Address]uint8) { delete(m, weth) }},
		"extra_token":           {"aave_supply", func(m map[core.Address]uint8) { m[weth] = 18 }},
		"extra_token_on_rocket": {"rocketpool_deposit", func(m map[core.Address]uint8) { m[weth] = 18 }},
		"wsteth_target_missing": {"wsteth_wrap", func(m map[core.Address]uint8) { delete(m, mustParse(t, testWstETH)) }},
		"approved_token_with_8": {"erc20_approve_revoke", func(m map[core.Address]uint8) { m[usdc] = 8 }},
	} {
		req := signCallCaseNamed(t, c.of).request(testAddrValid)
		c.mutate(req.TokenDecimals)
		assertSignCallRefused(t, name, req)
	}
	req := signCallCaseNamed(t, "aave_supply").request(testAddrValid)
	req.TokenDecimals = nil
	assertSignCallRefused(t, "no decimals table", req)
}

// The same deposit() bytes decode by the role of the contract they are sent to.
func TestSignCallDecodesByTarget(t *testing.T) {
	deposit := signCallCaseNamed(t, "weth_deposit")
	rocket := signCallCaseNamed(t, "rocketpool_deposit")
	if !bytes.Equal(deposit.data, rocket.data) {
		t.Fatal("the two deposit() calls differ")
	}
	for _, tc := range []signCallCase{deposit, rocket} {
		b, opened := newSignCallBridge(t)
		_, sess := signCallSession(t, b, opened, tc.request(testAddrValid))
		if sess.SignCall.View.Kind != tc.view.Kind {
			t.Errorf("deposit() to %s decoded as %s, want %s", tc.to, sess.SignCall.View.Kind, tc.view.Kind)
		}
	}
	for _, to := range []string{testUSDC, testAavePool, testSwapRouter, testRecipientValid} {
		req := deposit.request(testAddrValid)
		req.To, req.Call.Target = to, to
		if err := assertSignCallRefused(t, "deposit() to "+to, req); !errors.Is(err, decode.ErrUnknownCall) {
			t.Errorf("deposit() to %s: err = %v, want ErrUnknownCall", to, err)
		}
	}
	req := deposit.request(testAddrValid)
	req.Targets = nil
	assertSignCallRefused(t, "no targets", req)
}

// viewStrings lists every typed string field of a view.
func viewStrings(v *CallView) (addresses, amounts map[string]*string) {
	return map[string]*string{
		"target": &v.Target, "token": &v.Token.Address, "tokenIn": &v.TokenIn.Address, "tokenOut": &v.TokenOut.Address,
		"spender": &v.Spender, "recipient": &v.Recipient, "onBehalfOf": &v.OnBehalfOf,
	}, map[string]*string{
		"amount": &v.Amount, "amountIn": &v.AmountIn, "amountOut": &v.AmountOut, "minOut": &v.MinOut, "maxIn": &v.MaxIn,
	}
}

func TestStartSignCallRefusesEveryViewFieldMutation(t *testing.T) {
	for _, tc := range signCallCases(t, testAddrValid) {
		mutated := func(name string, mutate func(*CallView)) {
			t.Helper()
			req := tc.request(testAddrValid)
			mutate(&req.Call)
			if req.Call == tc.view {
				t.Fatalf("%s/%s: mutation did not change the view", tc.name, name)
			}
			assertSignCallRefused(t, tc.name+"/"+name, req)
		}

		// Every typed field, whether the kind carries it or not, set to another well-formed value.
		addresses, amounts := viewStrings(new(CallView))
		for field := range addresses {
			mutated(field, func(v *CallView) { a, _ := viewStrings(v); *a[field] = testAddrBadCaseFixed })
		}
		for field := range amounts {
			mutated(field, func(v *CallView) { _, a := viewStrings(v); *a[field] = "7" })
		}
		mutated("fee", func(v *CallView) { v.Fee = 100 })
		mutated("deadline", func(v *CallView) { v.Deadline++ })
		mutated("max", func(v *CallView) { v.Max = !v.Max })
		mutated("kind", func(v *CallView) {
			v.Kind = "aave_supply"
			if tc.view.Kind == "aave_supply" {
				v.Kind = "aave_repay"
			}
		})
		mutated("kind_unknown", func(v *CallView) { v.Kind = "erc20_transfer" })

		// The right value in a form that is not canonical.
		view := tc.view
		addresses, amounts = viewStrings(&view)
		for field, value := range addresses {
			if *value != "" {
				mutated(field+"_lowercase", func(v *CallView) { a, _ := viewStrings(v); *a[field] = strings.ToLower(*a[field]) })
			}
		}
		for field, value := range amounts {
			if *value != "" {
				mutated(field+"_leading_zero", func(v *CallView) { _, a := viewStrings(v); *a[field] = "0" + *a[field] })
			}
		}
	}
}

// testAddrBadCaseFixed is a well-formed EIP-55 address that no case uses.
const testAddrBadCaseFixed = "0x90F79bf6EB2c4f870365E785982E1f101E93b906"

// The page shows what Labels gives for the decoded addresses. A request may leave
// its display metadata out, and the bridge fills it from the lookup.
func TestStartSignCallTakesDisplayMetadataFromLabels(t *testing.T) {
	for _, tc := range signCallCases(t, testAddrValid) {
		req := tc.request(testAddrValid)
		req.Call = typedFields(tc.view)
		_, session, err := validateSignCallRequest(req, testNow)
		if err != nil {
			t.Fatalf("%s without display metadata: %v", tc.name, err)
		}
		if session.View != tc.view {
			t.Errorf("%s: session view %+v, want the lookup's %+v", tc.name, session.View, tc.view)
		}
	}
}

// Metadata that a request sets must be exactly the lookup's.
func TestStartSignCallRefusesMetadataThatIsNotTheLookups(t *testing.T) {
	for name, bad := range map[string]struct {
		of     string
		mutate func(*CallView)
	}{
		"usdc_with_18_decimals":          {"erc20_approve", func(v *CallView) { v.Token.Decimals = 18 }},
		"weth_labelled_usdc":             {"aave_borrow", func(v *CallView) { v.Token.Symbol, v.Token.Decimals = "USDC", 6 }},
		"venue_your_own_account":         {"erc20_approve_revoke", func(v *CallView) { v.Venue = "your own account" }},
		"venue_of_the_other_protocol":    {"erc20_approve_revoke", func(v *CallView) { v.Venue = "Uniswap v3" }},
		"venue_for_an_unlisted_spender":  {"erc20_approve_revoke_unlisted", func(v *CallView) { v.Venue = "Aave v3" }},
		"venue_contract_of_another":      {"erc20_approve", func(v *CallView) { v.VenueContract = testAavePool }},
		"symbol_only_wrong":              {"uniswap_v3_exact_in", func(v *CallView) { v.TokenOut.Symbol = "DAI" }},
		"decimals_without_symbol":        {"uniswap_v3_exact_out", func(v *CallView) { v.TokenIn.Symbol = "" }},
		"symbol_markup":                  {"erc20_approve", func(v *CallView) { v.Token.Symbol = "<b>USDC</b>" }},
		"symbol_for_absent_token":        {"erc20_approve", func(v *CallView) { v.TokenIn.Symbol = "DAI" }},
		"decimals_for_absent_token":      {"weth_withdraw", func(v *CallView) { v.Token.Decimals = 18 }},
		"venue_on_weth_call":             {"weth_deposit", func(v *CallView) { v.Venue = "WETH" }},
		"venue_on_staking_call":          {"lido_submit", func(v *CallView) { v.Venue = "Lido" }},
		"venue_contract_on_weth_call":    {"weth_withdraw", func(v *CallView) { v.VenueContract = testWETH }},
		"venue_contract_lowercase":       {"aave_supply", func(v *CallView) { v.VenueContract = strings.ToLower(testAavePool) }},
		"symbol_in_another_letter_case":  {"aave_supply", func(v *CallView) { v.Token.Symbol = "usdc" }},
		"venue_in_another_letter_case":   {"aave_repay", func(v *CallView) { v.Venue = "aave v3" }},
		"decimals_of_the_other_token_in": {"uniswap_v3_exact_in", func(v *CallView) { v.TokenIn.Decimals = 18 }},
		"v2_venue_named_v3":              {"uniswap_v2_eth_for_tokens", func(v *CallView) { v.Venue = "Uniswap v3" }},
		"wrap_token_labelled_wsteth":     {"wsteth_wrap", func(v *CallView) { v.Token.Symbol = "wstETH" }},
	} {
		req := signCallCaseNamed(t, bad.of).request(testAddrValid)
		bad.mutate(&req.Call)
		assertSignCallRefused(t, name, req)
	}
}

// failingLabels returns test labels with one change.
func failingLabels(change func(testLabels)) testLabels {
	l := newTestLabels()
	change(l)
	return l
}

// A contract that the lookup does not know, or a label that the page cannot show,
// stops the call before any browser opens, whatever the request's metadata says.
func TestStartSignCallRefusesWhatTheLookupCannotLabel(t *testing.T) {
	missing := assertSignCallRefused
	req := signCallCaseNamed(t, "aave_supply").request(testAddrValid)
	req.Labels = nil
	missing(t, "nil lookup", req)

	noUSDC := failingLabels(func(l testLabels) { delete(l.tokens, testUSDC) })
	noWETH := failingLabels(func(l testLabels) { delete(l.tokens, testWETH) })
	noStETH := failingLabels(func(l testLabels) { delete(l.tokens, testStETH) })
	noWstETH := failingLabels(func(l testLabels) { delete(l.tokens, testWstETH) })
	noRouter := failingLabels(func(l testLabels) { delete(l.protocols, testSwapRouter) })
	noV2 := failingLabels(func(l testLabels) { delete(l.protocols, testV2Router) })
	noPool := failingLabels(func(l testLabels) { delete(l.protocols, testAavePool) })
	// The approve's venue is looked up by its spender, never by the token it targets.
	tokenAsProtocol := failingLabels(func(l testLabels) { delete(l.protocols, testSwapRouter); l.protocols[testUSDC] = "Uniswap v3" })
	for name, c := range map[string]struct {
		of     string
		labels Labels
	}{
		"approve_token_unknown":     {"erc20_approve", noUSDC},
		"approve_spender_unknown":   {"erc20_approve", noRouter},
		"approve_venue_by_target":   {"erc20_approve", tokenAsProtocol},
		"swap_token_in_unknown":     {"uniswap_v3_exact_in", noUSDC},
		"swap_token_out_unknown":    {"uniswap_v3_exact_out", noWETH},
		"swap_router_unknown":       {"uniswap_v3_exact_in", noRouter},
		"v2_router_unknown":         {"uniswap_v2_tokens_for_eth", noV2},
		"supply_asset_unknown":      {"aave_supply", noUSDC},
		"borrow_asset_unknown":      {"aave_borrow", noWETH},
		"withdraw_pool_unknown":     {"aave_withdraw_max", noPool},
		"deposit_target_unknown":    {"weth_deposit", noWETH},
		"withdraw_target_unknown":   {"weth_withdraw", noWETH},
		"submit_target_unknown":     {"lido_submit", noStETH},
		"stake_wrap_target_unknown": {"lido_stake_wrap", noWstETH},
		"wrap_token_unknown":        {"wsteth_wrap", noStETH},
		"weth_with_6_decimals":      {"weth_deposit", failingLabels(func(l testLabels) { l.tokens[testWETH] = TokenLabel{"WETH", 6} })},
		"weth_with_another_symbol":  {"weth_withdraw", failingLabels(func(l testLabels) { l.tokens[testWETH] = TokenLabel{"WETH9", 18} })},
		"steth_with_another_symbol": {"lido_submit", failingLabels(func(l testLabels) { l.tokens[testStETH] = TokenLabel{"STETH", 18} })},
		"symbol_markup":             {"erc20_approve", failingLabels(func(l testLabels) { l.tokens[testUSDC] = TokenLabel{"<b>USDC</b>", 6} })},
		"symbol_space":              {"erc20_approve", failingLabels(func(l testLabels) { l.tokens[testUSDC] = TokenLabel{"US DC", 6} })},
		"symbol_bidi":               {"erc20_approve", failingLabels(func(l testLabels) { l.tokens[testUSDC] = TokenLabel{"USDC‮", 6} })},
		"symbol_zero_width":         {"erc20_approve", failingLabels(func(l testLabels) { l.tokens[testUSDC] = TokenLabel{"US​DC", 6} })},
		"symbol_empty":              {"aave_supply", failingLabels(func(l testLabels) { l.tokens[testUSDC] = TokenLabel{"", 6} })},
		"symbol_too_long":           {"aave_supply", failingLabels(func(l testLabels) { l.tokens[testUSDC] = TokenLabel{strings.Repeat("A", 17), 6} })},
		"symbol_eth_for_a_token":    {"aave_borrow", failingLabels(func(l testLabels) { l.tokens[testWETH] = TokenLabel{"eth", 18} })},
		"decimals_too_large":        {"uniswap_v3_exact_in", failingLabels(func(l testLabels) { l.tokens[testWETH] = TokenLabel{"WETH", maxTokenDecimals + 1} })},
		"protocol_markup":           {"aave_borrow", failingLabels(func(l testLabels) { l.protocols[testAavePool] = "<script>" })},
		"protocol_newline":          {"aave_borrow", failingLabels(func(l testLabels) { l.protocols[testAavePool] = "Aave\nv3" })},
		"protocol_leading_space":    {"aave_repay", failingLabels(func(l testLabels) { l.protocols[testAavePool] = " Aave v3" })},
		"protocol_empty":            {"uniswap_v3_exact_out", failingLabels(func(l testLabels) { l.protocols[testSwapRouter] = "" })},
		"protocol_too_long":         {"uniswap_v3_exact_out", failingLabels(func(l testLabels) { l.protocols[testSwapRouter] = strings.Repeat("a", maxVenueLabelLen+1) })},
	} {
		req := signCallCaseNamed(t, c.of).request(testAddrValid)
		req.Labels = c.labels
		missing(t, name, req)
		// Without metadata in the request the answer is the same.
		req.Call = typedFields(req.Call)
		missing(t, name+"/no_request_metadata", req)
	}

	// A revoke may name a spender the lookup does not know: the page shows its address.
	revoke := signCallCaseNamed(t, "erc20_approve_revoke")
	req = revoke.request(testAddrValid)
	req.Labels = noPool
	req.Call = typedFields(req.Call)
	_, session, err := validateSignCallRequest(req, testNow)
	if err != nil || session.View.Venue != "" || session.View.VenueContract != "" {
		t.Fatalf("revoke of an unlabelled spender: view %+v, err %v", session, err)
	}
}

// CheckTargets, Labels and BeforeOpen are caller code that runs after the decode. A
// caller that changes its own slice there, or later, does not change the bytes the page
// receives, which are the bytes Go decoded.
func TestStartSignCallKeepsItsOwnCopyOfTheCalldata(t *testing.T) {
	tc := signCallCaseNamed(t, "erc20_approve")
	flip := func(data []byte) { data[len(data)-1] ^= 0xff }
	for name, hook := range map[string]func(*SignCallRequest, []byte){
		"check_targets": func(r *SignCallRequest, data []byte) {
			r.CheckTargets = func(decode.DefiCall) error { flip(data); return nil }
		},
		"labels": func(r *SignCallRequest, data []byte) {
			flipped := false
			r.Labels = mutatingLabels{newTestLabels(), func() {
				if !flipped {
					flip(data)
					flipped = true
				}
			}}
		},
		"before_open": func(r *SignCallRequest, data []byte) {
			r.BeforeOpen = func(context.Context, Operation) error { flip(data); return nil }
		},
		"after_return": func(*SignCallRequest, []byte) {},
	} {
		data := bytes.Clone(tc.data)
		req := tc.request(testAddrValid)
		req.Data = data
		hook(&req, data)
		b, opened := newSignCallBridge(t)
		_, sess := signCallSession(t, b, opened, req)
		if name == "after_return" {
			flip(data)
		}
		if bytes.Equal(data, tc.data) {
			t.Fatalf("%s: the hook did not change the caller's slice", name)
		}
		if want := "0x" + hex.EncodeToString(tc.data); sess.SignCall.DataHex != want {
			t.Errorf("%s: page receives %s, want the decoded bytes %s", name, sess.SignCall.DataHex, want)
		}
	}
}

// mutatingLabels runs mutate on every token lookup.
type mutatingLabels struct {
	testLabels
	mutate func()
}

func (l mutatingLabels) Token(a core.Address) (TokenLabel, bool) {
	l.mutate()
	return l.testLabels.Token(a)
}

// A swap whose deadline is not after the bridge clock can only revert, so it never opens.
func TestStartSignCallRefusesASwapWhoseDeadlinePassed(t *testing.T) {
	for _, name := range []string{"uniswap_v3_exact_in", "uniswap_v3_exact_out", "uniswap_v2_eth_for_tokens", "uniswap_v2_tokens_for_eth"} {
		tc := signCallCaseNamed(t, name)
		for _, at := range []int64{testDeadline, testDeadline + 1} {
			opened := false
			b := newTestInProcessBridge(t, Config{
				OpenURL: func(context.Context, string, string) error { opened = true; return nil },
				Clock:   func() time.Time { return time.Unix(at, 0) },
			})
			_, err := b.StartSignCall(context.Background(), "com.google.Chrome", tc.request(testAddrValid))
			if !errors.Is(err, ErrInvalidSignCallRequest) || !strings.Contains(err.Error(), "deadline") || opened || b.ActiveOperation() != nil {
				t.Errorf("%s at %d: err = %v, want a deadline refusal", name, at, err)
			}
		}
		if _, _, err := validateSignCallRequest(tc.request(testAddrValid), time.Unix(testDeadline-1, 0)); err != nil {
			t.Errorf("%s one second before its deadline: %v", name, err)
		}
	}
	// Kinds without a deadline do not depend on the clock.
	if _, _, err := validateSignCallRequest(signCallCaseNamed(t, "erc20_approve").request(testAddrValid), time.Unix(1<<40, 0)); err != nil {
		t.Errorf("approve with a late clock: %v", err)
	}
}

func TestStartSignCallRefusesEveryCalldataMutation(t *testing.T) {
	for _, tc := range signCallCases(t, testAddrValid) {
		mutated := func(name string, mutate func(*SignCallRequest)) error {
			t.Helper()
			req := tc.request(testAddrValid)
			req.Data = append([]byte(nil), tc.data...)
			mutate(&req)
			return assertSignCallRefused(t, tc.name+"/"+name, req)
		}

		for word := 0; word < (len(tc.data)-4)/32; word++ {
			start := 4 + word*32
			mutated("word_"+strconv.Itoa(word)+"_low_bit", func(r *SignCallRequest) { r.Data[start+31] ^= 0x01 })
			mutated("word_"+strconv.Itoa(word)+"_high_byte", func(r *SignCallRequest) { r.Data[start] ^= 0x01 })
		}
		mutated("extended", func(r *SignCallRequest) { r.Data = append(r.Data, 0x00) })
		if len(tc.data) == 0 {
			continue
		}
		mutated("truncated", func(r *SignCallRequest) { r.Data = r.Data[:len(r.Data)-1] })
		if err := mutated("selector", func(r *SignCallRequest) { r.Data[3] ^= 0x01 }); !errors.Is(err, decode.ErrUnknownCall) {
			t.Errorf("%s/selector: err = %v, want ErrUnknownCall", tc.name, err)
		}
	}
}

func TestStartSignCallValueRules(t *testing.T) {
	payable := map[string]bool{
		"weth_deposit": true, "uniswap_v2_eth_for_tokens": true, "lido_submit": true, "lido_stake_wrap": true, "rocketpool_deposit": true,
	}
	for _, tc := range signCallCases(t, testAddrValid) {
		req := tc.request(testAddrValid)
		if !payable[tc.name] {
			req.ValueWei = core.WeiFromUint64(1)
			assertSignCallRefused(t, tc.name+" with value", req)
			continue
		}
		req.ValueWei = core.ZeroUnits()
		assertSignCallRefused(t, tc.name+" without value", req)
		req.ValueWei = core.WeiFromUint64(tc.value.BigInt().Uint64() + 1)
		assertSignCallRefused(t, tc.name+" with a value the view does not state", req)
	}
}

func TestStartSignCallBindsTargetToView(t *testing.T) {
	for _, tc := range signCallCases(t, testAddrValid) {
		req := tc.request(testAddrValid)
		req.To = testRecipientValid
		assertSignCallRefused(t, tc.name+" sent to a contract the view does not name", req)
	}
}

func TestStartSignCallRefusesBadEnvelope(t *testing.T) {
	valid := signCallCases(t, testAddrValid)[0]
	for name, mutate := range map[string]func(*SignCallRequest){
		"mainnet":           func(r *SignCallRequest) { r.ChainID = core.Mainnet },
		"unsupported_chain": func(r *SignCallRequest) { r.ChainID = core.ChainID(137) },
		"lowercase_from":    func(r *SignCallRequest) { r.From = testAddrLower },
		"bad_checksum_from": func(r *SignCallRequest) { r.From = testAddrBadCase },
		"zero_from":         func(r *SignCallRequest) { r.From = "0x0000000000000000000000000000000000000000" },
		"lowercase_to":      func(r *SignCallRequest) { r.To = strings.ToLower(r.To) },
		"zero_to":           func(r *SignCallRequest) { r.To = "0x0000000000000000000000000000000000000000" },
		"empty_calldata":    func(r *SignCallRequest) { r.Data = nil },
	} {
		req := valid.request(testAddrValid)
		mutate(&req)
		assertSignCallRefused(t, name, req)
	}
}

func TestTransfersStayOnSignTxAndDefiCallsStayOnSignCall(t *testing.T) {
	amount := core.UnitsFromUint64(32500000)
	transferData := makeERC20TransferCalldata(t, testRecipientValid, amount)
	transferSummary := CallSummary{Kind: "erc20", Asset: "USDC", Recipient: testRecipientValid, Token: testUSDC, Amount: amount.String(), Decimals: 6}
	ethAmount := core.UnitsFromUint64(250000000000000000)
	ethSummary := CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: ethAmount.String(), Decimals: 18}
	targets := anvilTargets(t)

	// A transfer is refused through StartSignCall whatever the view claims.
	usdc := TokenView{Address: testUSDC, Symbol: "USDC", Decimals: 6}
	for name, view := range map[string]CallView{
		"as_approve":  {Kind: "erc20_approve", Target: testUSDC, Venue: "Uniswap v3", Token: usdc, Spender: testRecipientValid, Amount: amount.String()},
		"as_transfer": {Kind: "erc20", Target: testUSDC, Token: usdc, Recipient: testRecipientValid, Amount: amount.String()},
	} {
		err := assertSignCallRefused(t, "erc20 transfer "+name, SignCallRequest{
			From: testAddrValid, To: testUSDC, ChainID: core.Anvil, Data: transferData, Call: view,
			Targets: targets, GasLimit: testGasLimit, CheckTargets: anyTarget, Labels: newTestLabels(),
		})
		if !errors.Is(err, decode.ErrUnknownCall) {
			t.Errorf("erc20 transfer %s: err = %v, want ErrUnknownCall", name, err)
		}
	}
	assertSignCallRefused(t, "eth transfer", SignCallRequest{
		From: testAddrValid, To: testRecipientValid, ChainID: core.Anvil, ValueWei: ethAmount,
		Call:    CallView{Kind: "weth_deposit", Target: testRecipientValid, Amount: ethAmount.String()},
		Targets: targets, GasLimit: testGasLimit, CheckTargets: anyTarget, Labels: newTestLabels(),
	})

	// The same transfers are still accepted through StartSignTx.
	b, _ := newSignCallBridge(t)
	for name, req := range map[string]SignTxRequest{
		"erc20": {From: testAddrValid, To: testUSDC, ChainID: core.Anvil, Data: transferData, Summary: transferSummary},
		"eth":   {From: testAddrValid, To: testRecipientValid, ChainID: core.Anvil, ValueWei: ethAmount, Summary: ethSummary},
	} {
		op, err := b.StartSignTx(context.Background(), "com.google.Chrome", req)
		if err != nil || op.Kind != KindSignTx {
			t.Errorf("StartSignTx(%s) = %+v, %v", name, op, err)
		}
	}

	// A DeFi call is still refused through StartSignTx whatever the summary claims. The
	// one exception is lido_stake_wrap: plain ETH sent to wstETH is a value transfer, so
	// sign_tx accepts it as one, and wstETH credits the sender.
	for _, tc := range signCallCases(t, testAddrValid) {
		if tc.name == "lido_stake_wrap" {
			continue
		}
		for name, summary := range map[string]CallSummary{
			"erc20": {Kind: "erc20", Asset: "USDC", Recipient: testRecipientValid, Token: tc.to, Amount: "100000000", Decimals: 6},
			"eth":   {Kind: "eth", Asset: "ETH", Recipient: tc.to, Amount: tc.value.String(), Decimals: 18},
		} {
			_, err := b.StartSignTx(context.Background(), "com.google.Chrome", SignTxRequest{
				From: testAddrValid, To: tc.to, ChainID: core.Anvil, ValueWei: tc.value, Data: tc.data, Summary: summary,
			})
			if !errors.Is(err, ErrInvalidSignRequest) {
				t.Errorf("StartSignTx(%s as %s) err = %v, want ErrInvalidSignRequest", tc.name, name, err)
			}
		}
	}
}

func TestKindSignCallResultReusesSignTxShapeUnderItsOwnKind(t *testing.T) {
	var opened string
	var got Result
	delivered := 0
	b := newTestInProcessBridge(t, Config{
		OpenURL:  func(_ context.Context, _, url string) error { opened = url; return nil },
		OnResult: func(_ context.Context, res Result) error { got = res; delivered++; return nil },
	})
	tc := signCallCaseNamed(t, "erc20_approve")
	op, sess := signCallSession(t, b, &opened, tc.request(testAddrValid))
	session := sess.SessionToken

	head := `{"operationId":"` + op.OperationID + `","status":"ok","address":"`
	for name, body := range map[string]string{
		"wrong_signer":       head + testRecipientValid + `","chainIdHex":"0x7a69","txHash":"` + testTxHashHex + `"}`,
		"wrong_chain":        head + testAddrValid + `","chainIdHex":"0xaa36a7","txHash":"` + testTxHashHex + `"}`,
		"zero_tx_hash":       head + testAddrValid + `","chainIdHex":"0x7a69","txHash":"0x` + strings.Repeat("0", 64) + `"}`,
		"missing_tx_hash":    head + testAddrValid + `","chainIdHex":"0x7a69"}`,
		"smuggled_batch_id":  head + testAddrValid + `","chainIdHex":"0x7a69","txHash":"` + testTxHashHex + `","batchCallId":"b1"}`,
		"smuggled_grant":     head + testAddrValid + `","chainIdHex":"0x7a69","txHash":"` + testTxHashHex + `","rawGrantJson":{}}`,
		"atomic_unsupported": `{"operationId":"` + op.OperationID + `","status":"atomic_unsupported"}`,
		"txhash_on_rejected": `{"operationId":"` + op.OperationID + `","status":"rejected","txHash":"` + testTxHashHex + `"}`,
	} {
		rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", session, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad result %s = %d (%s), want 400", name, rec.Code, rec.Body.String())
		}
	}
	if delivered != 0 {
		t.Fatalf("a refused result was delivered: %+v", got)
	}

	ok := head + testAddrValid + `","chainIdHex":"0x7a69","txHash":"` + testTxHashHex + `","providerName":"MetaMask"}`
	if rec := doHandlerReq(b, http.MethodPost, "/result", ExpectedHost, ExpectedOrigin, "application/json", session, ok); rec.Code != http.StatusOK {
		t.Fatalf("valid /result = %d (%s)", rec.Code, rec.Body.String())
	}
	if got.Kind != KindSignCall || got.Status != StatusOK || got.SignTx != nil || got.DisableGrant != nil || got.SignCall == nil ||
		got.SignCall.From.Checksum() != testAddrValid || got.SignCall.ChainID != core.Anvil || got.SignCall.TxHash[0] != 0xaa {
		t.Fatalf("unexpected sign call result: %+v", got)
	}
	if b.ActiveOperation() != nil {
		t.Fatal("the result did not consume the operation")
	}
}

func TestSignCallRequiresBindingBeforeOpeningBrowser(t *testing.T) {
	refused := errors.New("binding unavailable")
	b, opened := newSignCallBridge(t)
	req := signCallCases(t, testAddrValid)[0].request(testAddrValid)
	req.BeforeOpen = func(_ context.Context, op Operation) error {
		if *opened != "" || b.ActiveOperation() != nil || op.Kind != KindSignCall || op.OperationID == "" {
			t.Fatalf("operation published before binding: %+v", op)
		}
		return refused
	}
	if _, err := b.StartSignCall(context.Background(), "com.google.Chrome", req); !errors.Is(err, refused) || *opened != "" || b.ActiveOperation() != nil {
		t.Fatalf("unbound call launched: opened=%q, err=%v", *opened, err)
	}
}

// CallView mirrors decode.DefiCall by hand. A field added to the decoder must be
// added to the view, to TypedCallView, and to the page before this list changes.
func TestCallViewCoversEveryDecodedField(t *testing.T) {
	want := []string{
		"Kind", "Target", "ValueWei", "Token", "TokenIn", "TokenOut", "Spender", "Recipient", "OnBehalfOf",
		"Amount", "AmountIn", "AmountOut", "MinOut", "MaxIn", "Fee", "Deadline", "RateMode", "Max", "Lighter", "Flash", "CCTP", "Position",
	}
	typ := reflect.TypeFor[decode.DefiCall]()
	var got []string
	for i := range typ.NumField() {
		got = append(got, typ.Field(i).Name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decode.DefiCall fields = %v, want %v", got, want)
	}
}

// The page keeps its own selector constants. Each one must be the selector of the
// signature it claims, and the cases here use the same ones.
func TestEmbeddedBundleDefiSelectorsMatchSignatures(t *testing.T) {
	raw, err := embeddedAssets.ReadFile("embedded/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for signature, testSelector := range map[string]string{
		"approve(address,uint256)":                                         selApprove,
		"deposit()":                                                        selWETHDeposit,
		"withdraw(uint256)":                                                selWETHWithdraw,
		"multicall(uint256,bytes[])":                                       selMulticall,
		"exactInputSingle" + testSwapStructSign:                            selExactIn,
		"exactOutputSingle" + testSwapStructSign:                           selExactOut,
		"swapExactETHForTokens(uint256,address[],address,uint256)":         selV2ETHForTokens,
		"swapExactTokensForETH(uint256,uint256,address[],address,uint256)": selV2TokensForETH,
		"supply(address,uint256,address,uint16)":                           selAaveSupply,
		"withdraw(address,uint256,address)":                                selAaveWithdraw,
		"borrow(address,uint256,uint256,uint16,address)":                   selAaveBorrow,
		"repay(address,uint256,uint256,address)":                           selAaveRepay,
		"submit(address)":                                                  selLidoSubmit,
		"wrap(uint256)":                                                    selWstETHWrap,
		"depositETHTo(address,uint32,bytes)":                               "9a2ac6d5",
		"unsafeCreateRetryableTicket(address,uint256,uint256,address,address,uint256,uint256,bytes)": "6e6e8a6a",
		"depositForBurnWithHook(uint256,uint32,bytes32,address,bytes32,uint256,uint32,bytes)":        "779b432d",
		"mint((address,address,uint24,int24,int24,uint256,uint256,uint256,uint256,address,uint256))": "88316456",
		"increaseLiquidity((uint256,uint256,uint256,uint256,uint256,uint256))":                       "219f5d17",
		"decreaseLiquidity((uint256,uint128,uint256,uint256,uint256))":                               "0c49ccbe",
		"collect((uint256,address,uint128,uint128))":                                                 "fc6f7865",
		"burn(uint256)":      "42966c68",
		"multicall(bytes[])": "ac9650d8",
	} {
		h := sha3.NewLegacyKeccak256()
		_, _ = h.Write([]byte(signature))
		selector := hex.EncodeToString(h.Sum(nil)[:4])
		if selector != testSelector {
			t.Errorf("%s: test selector %s, keccak gives %s", signature, testSelector, selector)
		}
		if !bytes.Contains(raw, []byte(`"0x`+selector+`"`)) {
			t.Errorf("embedded/app.js has no selector constant 0x%s for %s", selector, signature)
		}
	}
}

// Role strings are the same in the registry, this package's copies and the page.
func TestSignCallRolesMatchRegistry(t *testing.T) {
	for copy, role := range map[string]registry.Role{roleWETH: registry.RoleWETH, roleStETH: registry.RoleStETH, roleWstETH: registry.RoleWstETH} {
		if copy != string(role) {
			t.Errorf("role copy %q, registry %q", copy, role)
		}
	}
	raw, err := embeddedAssets.ReadFile("embedded/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []registry.Role{
		registry.RoleWETH, registry.RoleUniswapV3Router, registry.RoleUniswapV2Router, registry.RoleAavePool,
		registry.RoleStETH, registry.RoleWstETH, registry.RoleRocketDepositPool,
	} {
		if !bytes.Contains(raw, []byte(`"`+string(role)+`"`)) {
			t.Errorf("embedded/app.js does not name the role %q", role)
		}
	}
}

// The registry check is the caller's duty, and the bridge makes it impossible to forget:
// it runs the caller's check on the call it decoded itself, before any browser opens.
func TestStartSignCallRequiresTheCallersTargetCheck(t *testing.T) {
	c := signCallCases(t, testAddrValid)[0]

	missing := c.request(testAddrValid)
	missing.CheckTargets = nil
	assertSignCallRefused(t, "nil target check", missing)

	foreign := errors.New("target is not a registry contract")
	refused := c.request(testAddrValid)
	refused.CheckTargets = func(decode.DefiCall) error { return foreign }
	if err := assertSignCallRefused(t, "failing target check", refused); !errors.Is(err, foreign) {
		t.Errorf("err = %v, want it to wrap the caller's error", err)
	}

	var seen []decode.DefiCall
	accepted := c.request(testAddrValid)
	accepted.CheckTargets = func(call decode.DefiCall) error { seen = append(seen, call); return nil }
	b, opened := newSignCallBridge(t)
	if _, err := b.StartSignCall(context.Background(), "com.google.Chrome", accepted); err != nil {
		t.Fatalf("StartSignCall with a passing target check: %v", err)
	}
	if *opened == "" {
		t.Fatal("an accepted call did not open the browser")
	}
	// The check saw the bridge's own decoding of the bytes, not the caller's view.
	if len(seen) != 1 || string(seen[0].Kind) != c.view.Kind || seen[0].Target.Checksum() != c.to {
		t.Fatalf("target check saw %+v, want one %s call to %s", seen, c.view.Kind, c.to)
	}
}
