package walletbridge

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"regexp"
	"strconv"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

// The flash calls of a call draft (DA-107) reach the page as sign_call sessions: the
// deployer call with the deployer's role, and the run with the sender's receiver named
// flash_receiver, its plan in the view and no venue.
func TestStartSignCallServesTheFlashCalls(t *testing.T) {
	tokens, _ := registry.Load(core.Sepolia)
	protocols, _ := registry.LoadProtocols(core.Sepolia)
	if protocols.Flash == nil {
		t.Fatal("the Sepolia protocol list pins no flash section")
	}
	targets := decode.NewTargets(protocols, tokens)
	usdc, _ := tokens.BySymbol("USDC")
	owner := mustParse(t, testAddrValid)
	word := func(a core.Address) []byte { w := make([]byte, 32); copy(w[12:], a[:]); return w }
	u := func(v uint64) []byte { return new(big.Int).SetUint64(v).FillBytes(make([]byte, 32)) }
	deploy := append(append(word(owner), decode.FlashCreationCode()...), word(owner)...)
	run := []byte{0x0b, 0xa9, 0x0a, 0x59}
	for _, w := range [][]byte{u(1), u(3000), word(usdc.Address), u(2_000_000), u(500), u(100), u(1), u(7), u(testDeadline)} {
		run = append(run, w...)
	}
	receiver := decode.FlashReceiver(protocols.Flash.Create2Deployer, owner)
	labels := testLabels{tokens: map[string]TokenLabel{usdc.Address.Checksum(): {"USDC", 6}}}
	check := func(decode.DefiCall) error { return nil }
	for _, tc := range []struct {
		to       core.Address
		data     []byte
		role     string
		decimals map[core.Address]uint8
	}{
		{protocols.Flash.Create2Deployer, deploy, "flash_create2_deployer", map[core.Address]uint8{}},
		{receiver, run, "flash_receiver", map[core.Address]uint8{usdc.Address: 6}},
	} {
		decoded, err := decode.DecodeCall(chain.Payload{ChainID: core.Sepolia, From: owner, To: tc.to, Data: tc.data}, targets)
		if err != nil {
			t.Fatalf("%s: decode: %v", tc.role, err)
		}
		view := TypedCallView(decoded)
		b, opened := newSignCallBridge(t)
		_, sess := signCallSession(t, b, opened, SignCallRequest{
			From: testAddrValid, To: tc.to.Checksum(), ChainID: core.Sepolia, Data: tc.data, Call: view,
			Targets: targets, GasLimit: testGasLimit, TokenDecimals: tc.decimals, CheckTargets: check, Labels: labels,
		})
		got := sess.SignCall
		if len(got.Roles) != 1 || got.Roles[tc.to.Checksum()] != tc.role || got.View.Venue != "" || got.View.Recipient != testAddrValid {
			t.Fatalf("%s: session roles %v view %+v", tc.role, got.Roles, got.View)
		}
		if tc.role == "flash_receiver" && (got.View.Flash != FlashView{Source: "uniswap", LoanFee: "3000", BuyFee: "500", SellFee: "100", MinMid: "1", MinProfit: "7"} || got.View.Token.Symbol != "USDC") {
			t.Fatalf("run view %+v", got.View)
		}
	}
}

// The page's flash constants are the selector of run(Plan) and the length of the creation
// code that Go pins.
func TestEmbeddedBundleFlashConstants(t *testing.T) {
	raw, err := embeddedAssets.ReadFile("embedded/app.js")
	if err != nil {
		t.Fatal(err)
	}
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte("run((uint8,uint24,address,uint256,uint24,uint24,uint256,uint256,uint256))"))
	if sel := h.Sum(nil)[:4]; !bytes.Contains(raw, []byte(`SELECTOR_FLASH_RUN = "0x`+hex.EncodeToString(sel)+`"`)) {
		t.Fatal("embedded/app.js has no SELECTOR_FLASH_RUN equal to the run(Plan) selector")
	}
	m := regexp.MustCompile(`FLASH_INIT_HEX_LENGTH = (\d+);`).FindSubmatch(raw)
	if m == nil || string(m[1]) != strconv.Itoa(2*len(decode.FlashCreationCode())) {
		t.Fatalf("embedded/app.js FLASH_INIT_HEX_LENGTH = %s, want %d", m, 2*len(decode.FlashCreationCode()))
	}
}
