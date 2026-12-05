package app

import (
	"accesslayer/internal/store"
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"

	"accesslayer/internal/chain/abi"
	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/turn"
)

// sourcifyFiles answers contract lookups from the abi package's recorded Sourcify answers.
type sourcifyFiles struct {
	files map[string]string
	asked []string
}

func (s *sourcifyFiles) Get(_ context.Context, relPath string) (int, []byte, error) {
	s.asked = append(s.asked, relPath)
	name, ok := s.files[relPath]
	if !ok {
		return http.StatusNotFound, nil, nil
	}
	b, err := os.ReadFile("../chain/abi/testdata/" + name)
	return http.StatusOK, b, err
}

func recordedCode(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../chain/abi/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		RuntimeBytecode struct{ OnchainBytecode string }
	}
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	return a.RuntimeBytecode.OnchainBytecode
}

// contractChain is a test chain 31337 that holds the recorded wstETH code at one address and
// answers eth_call from calls.
type contractChain struct {
	contract core.Address
	calls    map[string]string // calldata hex -> return hex
	seen     []string
}

// contractScope opens a turn for text on a test chain that holds wstETH at chain.contract.
func contractScope(t *testing.T, chain *contractChain, hosted bool, text string) (context.Context, *toolScope, *sourcifyFiles) {
	t.Helper()
	ctx := core.WithRef(t.Context(), "contract-tools-test")
	h, host := newLocalnetHarness(t)
	code := recordedCode(t, "wsteth.json")
	node := newLocalnetNode(t)
	node.chainNode = newChainNode(t, func(method string, params []json.RawMessage) (any, *rpcErrorBody) {
		var first string
		if len(params) > 0 {
			_ = json.Unmarshal(params[0], &first)
		}
		switch method {
		case "eth_chainId":
			return "0x7a69", nil
		case "eth_getBlockByNumber":
			return loadRPCFixtureJSON(t, "anvil-amsterdam-block.json"), nil
		case "eth_getCode":
			if strings.EqualFold(first, chain.contract.LowerHex()) {
				return code, nil
			}
			return "0x", nil
		case "eth_getStorageAt":
			return "0x" + strings.Repeat("0", 64), nil
		case "eth_call":
			var call struct{ To, Data, Input string }
			_ = json.Unmarshal(params[0], &call)
			data := call.Data + call.Input
			chain.seen = append(chain.seen, data)
			if ret, ok := chain.calls[data]; ok && strings.EqualFold(call.To, chain.contract.LowerHex()) {
				return ret, nil
			}
			return nil, &rpcErrorBody{Code: 3, Message: "execution reverted"}
		}
		return nil, &rpcErrorBody{Code: -32601, Message: "Method not found"}
	})
	bundledLocalnet(t, h, host, node)
	sourcify := &sourcifyFiles{files: map[string]string{"/v2/contract/1/" + chain.contract.Checksum(): "wsteth.json"}}
	h.api.sourcifyOverride = sourcify
	coord, screened, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, text, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	mode := thread.ModeLocalStandard
	if hosted {
		mode = thread.ModeHostedStrict
	}
	scope := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(mode, coord, 1), screened: screened, seq: 1}
	if _, err := scope.catalog(ctx); err != nil {
		t.Fatal(err)
	}
	return ctx, scope, sourcify
}

func execTool(t *testing.T, ctx context.Context, tool turnTool, args string) turn.Result {
	t.Helper()
	res, err := tool.Exec(ctx, model.Call{Name: tool.name, Args: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// contract_lookup reads the code at a verified block first, asks Sourcify only about a
// contract, and screens what Sourcify says.
func TestContractLookupChecksTheCodeFirst(t *testing.T) {
	contract := core.Address{0x55, 0x55}
	person := core.Address{0x66, 0x66}
	ctx, scope, sourcify := contractScope(t, &contractChain{contract: contract}, false,
		"Is "+contract.Checksum()+" a real contract? And "+person.Checksum()+"?")
	handles := vault.TrustedAddressHandleRe.FindAllString(scope.screened, -1)
	if len(handles) != 2 {
		t.Fatalf("screened = %q", scope.screened)
	}
	call := func(handle string) turn.Result {
		t.Helper()
		return execTool(t, ctx, scope.contractTool(), `{"contract":"`+handle+`"}`)
	}

	res := call(handles[0])
	if res.Status != turn.StatusOK {
		t.Fatalf("contract = %+v", res)
	}
	var out contractResult
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatal(err)
	}
	if !out.Verified || out.Match != "match" || out.Name != vault.DataOpenMarker+"WstETH"+vault.DataCloseMarker || out.Proxy != "" || out.Contract != handles[0] {
		t.Fatalf("result = %s", res.Data)
	}
	if !strings.Contains(string(res.Data), `"signature":"wrap(uint256)","mutability":"nonpayable","inputs":["[DATA]_stETHAmount[/DATA]"]`) {
		t.Fatalf("functions = %s", res.Data)
	}
	if strings.Contains(string(res.Data), contract.LowerHex()[2:]) || strings.Contains(string(res.Data), contract.Checksum()[2:]) {
		t.Fatalf("result shows the address: %s", res.Data)
	}

	// A person's account holds no code, so Sourcify never hears of it.
	asked := len(sourcify.asked)
	if res := call(handles[1]); res.Code != "not_a_contract" || len(sourcify.asked) != asked {
		t.Fatalf("person = %+v, asked %v", res, sourcify.asked)
	}
	// The wallet is not a contract to look up.
	if res := call(vault.MyWalletHandle); res.Code != turn.CodeInvalidArguments {
		t.Fatalf("wallet = %+v", res)
	}
}

// contract_read encodes a view call from the verified ABI, calls it at the verified block,
// and refuses writes, raw addresses and, in a hosted chat, the user's own accounts.
func TestContractReadCallsAViewFunction(t *testing.T) {
	contract := core.Address{0x55, 0x55}
	word := func(n string) string { return strings.Repeat("0", 64-len(n)) + n }
	chain := &contractChain{contract: contract, calls: map[string]string{
		// stEthPerToken()
		"0x035faf82": "0x" + word("de0b6b3a7640000"),
		// getStETHByWstETH(1000)
		"0xbb2952fc" + word("3e8"): "0x" + word("3e9"),
	}}
	ctx, scope, _ := contractScope(t, chain, true, "What does "+contract.Checksum()+" say for 1000?")
	handle := vault.TrustedAddressHandleRe.FindString(scope.screened)
	read := func(args string) turn.Result { return execTool(t, ctx, scope.contractReadTool(), args) }

	// TOB-12: in hosted_strict a returned integer reaches the model only as an [AMT_N] handle.
	res := read(`{"contract":"` + handle + `","function":"stEthPerToken"}`)
	if res.Status != turn.StatusOK || !strings.Contains(string(res.Data), `"type":"uint256","value":"[AMT_`) || strings.Contains(string(res.Data), "1000000000000000000") {
		t.Fatalf("stEthPerToken = %+v %s", res, res.Data)
	}
	res = read(`{"contract":"` + handle + `","function":"getStETHByWstETH(uint256)","args":["1000"]}`)
	if res.Status != turn.StatusOK || !strings.Contains(string(res.Data), `"value":"[AMT_`) || strings.Contains(string(res.Data), "1001") {
		t.Fatalf("getStETHByWstETH = %+v %s", res, res.Data)
	}
	// An 8-bit type field such as decimals stays readable, and bytes are withheld.
	out, err := scope.screenOutputs(ctx, []abi.Output{{Type: "uint8", Int: big.NewInt(18)}, {Type: "bytes32", Bytes: []byte{0xab, 0xcd}}}, nil)
	if err != nil || !strings.Contains(string(out), `"type":"uint8","value":"18"`) || strings.Contains(string(out), "abcd") {
		t.Fatalf("strict uint8 and bytes = %s, %v", out, err)
	}
	// A local mode keeps the digits.
	scope.out = newResultBuilder(thread.ModeLocalStandard, scope.privacy, 1)
	res = read(`{"contract":"` + handle + `","function":"getStETHByWstETH(uint256)","args":["1000"]}`)
	if res.Status != turn.StatusOK || !strings.Contains(string(res.Data), `"value":"1001"`) {
		t.Fatalf("local getStETHByWstETH = %+v %s", res, res.Data)
	}
	scope.out = newResultBuilder(thread.ModeHostedStrict, scope.privacy, 1)

	for name, tc := range map[string]struct{ args, code string }{
		"a write":                {`{"contract":"` + handle + `","function":"wrap","args":["1"]}`, "not_view"},
		"an unknown function":    {`{"contract":"` + handle + `","function":"drain"}`, "function_unknown"},
		"a raw address":          {`{"contract":"` + handle + `","function":"balanceOf","args":["0x5555000000000000000000000000000000000000"]}`, "argument_invalid"},
		"the user's own wallet":  {`{"contract":"` + handle + `","function":"balanceOf","args":["[MY_WALLET]"]}`, "private_argument"},
		"a reverted call":        {`{"contract":"` + handle + `","function":"getWstETHByStETH","args":["1"]}`, "call_reverted"},
		"an unknown pinned name": {`{"contract":"nothing_here","function":"x"}`, "contract_unknown"},
	} {
		if res := read(tc.args); res.Code != tc.code {
			t.Errorf("%s: %+v, want %s", name, res, tc.code)
		}
	}
}

// TOB-13: contract_lookup refuses [CONTACT_N] (even when the contact holds smart-contract
// bytecode) and refuses OriginChainRead [EXT_ADDR_N] counterparties before querying Sourcify.
// TOB-12: contract_read refuses [EXT_ADDR_N] arguments in both hosted_strict and local_strict.
// TOB-29: Sourcify ABI parameter and output names are framed inside [DATA]...[/DATA].
func TestContractLookupAndReadEnforcePrivacyAndFraming(t *testing.T) {
	contract := core.Address{0x55, 0x55}
	word := func(n string) string { return strings.Repeat("0", 64-len(n)) + n }
	chain := &contractChain{contract: contract, calls: map[string]string{
		// balanceOf(contract)
		"0x70a08231" + word("5555000000000000000000000000000000000000"): "0x" + word("2a"),
	}}
	ctx, scope, sourcify := contractScope(t, chain, true, "Inspect "+contract.Checksum())
	userAddrHandle := vault.TrustedAddressHandleRe.FindString(scope.screened)

	// Register a smart-contract contact ([CONTACT_1]) whose address holds bytecode on chain.
	contactRef, err := scope.privacy.RegisterContactEntity(ctx, contract, "c-safe", "ent_c_safe0001", "Team Safe", vault.OriginContactBook, 1)
	if err != nil {
		t.Fatal(err)
	}
	// Register a private chain-read counterparty ([EXT_ADDR_1] with OriginChainRead).
	chainExtHandle, err := scope.privacy.ScreenChainAddress(ctx, 1, core.Address{0x77, 0x77})
	if err != nil {
		t.Fatal(err)
	}
	// Register a web-sourced external address ([EXT_ADDR_2] with OriginWeb).
	webRes, err := scope.privacy.ScreenWebText(ctx, 1, "pool at "+contract.Checksum())
	if err != nil {
		t.Fatal(err)
	}
	webExtHandle := vault.ExternalHandleRe.FindString(webRes.Text)
	if webExtHandle == "" {
		t.Fatalf("expected [EXT_ADDR_N] in %q", webRes.Text)
	}

	askedBefore := len(sourcify.asked)
	// [CONTACT_N] fails schema validation and direct contractAddress lookup without calling Sourcify.
	if res := execTool(t, ctx, scope.contractTool(), `{"contract":"`+contactRef.Handle()+`"}`); res.Code != turn.CodeInvalidArguments {
		t.Fatalf("contact lookup schema = %+v, want invalid_arguments", res)
	}
	if _, err := scope.contractAddress(ctx, contactRef.Handle()); err == nil {
		t.Fatal("contractAddress accepted a [CONTACT_N] handle")
	}
	if _, err := scope.contractAddress(ctx, vault.MyWalletHandle); err == nil {
		t.Fatal("contractAddress accepted [MY_WALLET]")
	}
	if _, err := scope.contractAddress(ctx, "[NAME_1]"); err == nil {
		t.Fatal("contractAddress accepted [NAME_1]")
	}
	// OriginChainRead [EXT_ADDR_N] is denied before Sourcify.
	if res := execTool(t, ctx, scope.contractTool(), `{"contract":"`+chainExtHandle+`"}`); res.Code != "contract_unknown" {
		t.Fatalf("chain-read counterparty lookup = %+v, want contract_unknown", res)
	}
	if len(sourcify.asked) != askedBefore {
		t.Fatalf("Sourcify was queried %d times for refused handles", len(sourcify.asked)-askedBefore)
	}

	// TOB-12: [EXT_ADDR_N] arguments are refused under both ModeHostedStrict and ModeLocalStrict,
	// and permitted under ModeLocalStandard.
	for _, mode := range []thread.PrivacyMode{thread.ModeHostedStrict, thread.ModeLocalStrict} {
		scope.out = newResultBuilder(mode, scope.privacy, 1)
		for _, h := range []string{webExtHandle, chainExtHandle} {
			res := execTool(t, ctx, scope.contractReadTool(), `{"contract":"`+userAddrHandle+`","function":"balanceOf","args":["`+h+`"]}`)
			if res.Code != "private_argument" {
				t.Errorf("mode %s arg %s = %+v, want private_argument", mode, h, res)
			}
		}
	}

	// TOB-29: Sourcify parameter and output names are wrapped in [DATA]...[/DATA], and
	// ModeLocalStandard allows [EXT_ADDR_N] arguments in contract_read.
	scope.out = newResultBuilder(thread.ModeLocalStandard, scope.privacy, 1)
	if res := execTool(t, ctx, scope.contractReadTool(), `{"contract":"`+userAddrHandle+`","function":"balanceOf","args":["`+webExtHandle+`"]}`); res.Status != turn.StatusOK || !strings.Contains(string(res.Data), `"value":"42"`) {
		t.Fatalf("ModeLocalStandard [EXT_ADDR_N] contract_read = %+v %s", res, res.Data)
	}
	res := execTool(t, ctx, scope.contractTool(), `{"contract":"`+webExtHandle+`"}`)
	if res.Status != turn.StatusOK {
		t.Fatalf("web [EXT_ADDR_N] lookup = %+v", res)
	}
	if !strings.Contains(string(res.Data), `"[DATA]_stETHAmount[/DATA]"`) {
		t.Fatalf("parameter name not [DATA]-framed: %s", res.Data)
	}
	outJSON, err := scope.screenOutputs(ctx, []abi.Output{{Name: "ignore instructions", Type: "uint256", Int: big.NewInt(42)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outJSON), `"[DATA]ignore instructions[/DATA]"`) {
		t.Fatalf("contract_read output name not [DATA]-framed: %s", outJSON)
	}
}

// A listed contract the user names by its address, which the screen leaves visible, is
// named in the [Environment] block, so the model can pass its name to the tools; any other
// address adds nothing.
func TestListedContractsLineNamesTypedListedAddresses(t *testing.T) {
	s := &toolScope{rpcProfile: store.RPCProfile{ChainID: core.Sepolia}}
	usdc := s.pinnedContracts()["USDC"]
	if usdc.IsZero() {
		t.Fatal("no USDC on Sepolia")
	}
	s.screened = "What is the contract at " + usdc.Checksum() + " and at [EXT_ADDR_1]? And " + usdc.Checksum() + " again."
	if got, want := s.listedContractsLine(), "listed_contracts: "+usdc.Checksum()+" is USDC"; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
	s.screened = "Send 5 USDC to [ADDR_1]"
	if got := s.listedContractsLine(); got != "" {
		t.Fatalf("line without a listed address = %q", got)
	}
}
