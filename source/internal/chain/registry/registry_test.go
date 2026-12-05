package registry

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

func TestLoadAllowedChainsAndRefuseMainnet(t *testing.T) {
	sep, err := Load(core.Sepolia)
	if err != nil {
		t.Fatalf("Load(Sepolia): %v", err)
	}
	eth, ok := sep.BySymbol("eth")
	if !ok || !eth.IsNative() || eth.Decimals != 18 || !eth.Address.IsZero() {
		t.Fatalf("Sepolia ETH = %+v, ok=%v", eth, ok)
	}
	usdc, ok := sep.BySymbol("USDC")
	if !ok || usdc.IsNative() || usdc.Decimals != 6 || usdc.Address.Checksum() != "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238" {
		t.Fatalf("Sepolia USDC = %+v, ok=%v", usdc, ok)
	}
	if byAddr, ok := sep.ByAddress(usdc.Address); !ok || byAddr != usdc {
		t.Fatalf("ByAddress(USDC) = %+v, ok=%v", byAddr, ok)
	}
	if !sep.IsTokenContract(usdc.Address) {
		t.Fatal("IsTokenContract(USDC) = false")
	}

	anvil, err := Load(core.Anvil)
	if err != nil {
		t.Fatalf("Load(Anvil): %v", err)
	}
	// Chain 31337 is a copy of mainnet, so its tokens are the mainnet contracts. The
	// funded tokens carry the balance slot that the copy writes.
	var symbols []string
	for _, tok := range anvil.Tokens() {
		symbols = append(symbols, tok.Symbol)
	}
	if want := []string{"ETH", "WETH", "USDC", "DAI", "USDT", "WBTC", "stETH", "wstETH", "rETH"}; !slices.Equal(symbols, want) {
		t.Fatalf("Anvil tokens = %v, want %v", symbols, want)
	}
	for symbol, funded := range map[string]bool{"USDC": true, "DAI": true, "USDT": true, "WBTC": true, "WETH": false, "stETH": false, "wstETH": false, "rETH": false} {
		tok, _ := anvil.BySymbol(symbol)
		if _, ok := anvil.FundingSlot(tok.Address); ok != funded {
			t.Errorf("FundingSlot(%s) found = %v, want %v", symbol, ok, funded)
		}
	}
	if _, ok := sep.FundingSlot(usdc.Address); ok {
		t.Fatal("a Sepolia token has a funding slot")
	}

	if _, err := Load(core.Mainnet); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("Load(Mainnet) = %v, want ErrMainnetRefused", err)
	}
	if _, err := Load(core.ChainID(137)); !errors.Is(err, core.ErrUnsupportedChain) {
		t.Fatalf("Load(137) = %v, want ErrUnsupportedChain", err)
	}
	if _, err := Load(core.ChainID(8453)); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("Load(Base) = %v, want ErrMainnetRefused", err)
	}
}

// TestLoadL2Tokens proves each L2 test network lists ETH and Circle's USDC, and has no
// pinned protocol list yet.
func TestLoadL2Tokens(t *testing.T) {
	for chain, want := range map[core.ChainID]string{
		core.BaseSepolia:     "0x036CbD53842c5426634e7929541eC2318f3dCF7e",
		core.OPSepolia:       "0x5fd84259d66Cd46123540766Be93DFE6D43130D7",
		core.ArbitrumSepolia: "0x75faf114eafb1BDbe2F0316DF893fd58CE46AA4d",
	} {
		reg, err := Load(chain)
		if err != nil {
			t.Fatalf("Load(%d): %v", chain, err)
		}
		usdc, ok := reg.BySymbol("USDC")
		if !ok || usdc.Decimals != 6 || usdc.Address.Checksum() != want || len(reg.Tokens()) != 2 {
			t.Fatalf("chain %d tokens = %+v", chain, reg.Tokens())
		}
		if _, err := LoadProtocols(chain); !errors.Is(err, ErrNoProtocols) {
			t.Fatalf("LoadProtocols(%d) = %v, want ErrNoProtocols", chain, err)
		}
	}
}

func TestConfigurableAnvilTestTokens(t *testing.T) {
	customAddr, err := ParseChecksumAddress("0x52908400098527886E0F7030069857D2E4169EE7")
	if err != nil {
		t.Fatal(err)
	}
	extra := []Token{{Symbol: "MOCK", Name: "Mock Token", Decimals: 18, Address: customAddr}}

	// Allowed on Anvil.
	reg, err := LoadWithExtraTokens(core.Anvil, extra)
	if err != nil {
		t.Fatalf("LoadWithExtraTokens(Anvil): %v", err)
	}
	info, ok := reg.Asset("mock")
	if !ok || info.Symbol != "MOCK" || info.Decimals != 18 || info.IsNative || info.Contract != customAddr {
		t.Fatalf("Asset(mock) = %+v, ok=%v", info, ok)
	}
	// A listed symbol cannot be replaced by a configurable test token.
	if _, err := LoadWithExtraTokens(core.Anvil, []Token{{Symbol: "DAI", Decimals: 18, Address: customAddr}}); !errors.Is(err, ErrInvalidList) {
		t.Fatalf("LoadWithExtraTokens(duplicate DAI) = %v, want ErrInvalidList", err)
	}

	// Refused on Sepolia and Mainnet.
	if _, err := LoadWithExtraTokens(core.Sepolia, extra); !errors.Is(err, ErrExtraTokensForbidden) {
		t.Fatalf("LoadWithExtraTokens(Sepolia) = %v, want ErrExtraTokensForbidden", err)
	}
	if _, err := LoadWithExtraTokens(core.Mainnet, extra); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("LoadWithExtraTokens(Mainnet) = %v, want ErrMainnetRefused", err)
	}
}

func TestFrameworkV130Registry(t *testing.T) {
	want := map[string]string{
		DelegationManager:                 "0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3",
		EIP7702StatelessDeleGator:         "0x63c0c19a282a1B52b07dD5a65b58948A07DAE32B",
		EIP7702StatelessDeleGatorImpl:     "0x63c0c19a282a1B52b07dD5a65b58948A07DAE32B",
		NativeTokenTransferAmountEnforcer: "0xF71af580b9c3078fbc2BBF16FbB8EEd82b330320",
		NativeTokenPeriodTransferEnforcer: "0x9BC0FAf4Aca5AE429F4c06aEEaC517520CB16BD9",
		ERC20TransferAmountEnforcer:       "0xf100b0819427117EcF76Ed94B358B1A5b5C6D2Fc",
		ERC20PeriodTransferEnforcer:       "0x474e3Ae7E169e940607cC624Da8A15Eb120139aB",
		AllowedTargetsEnforcer:            "0x7F20f61b1f09b08D970938F6fa563634d65c4EeB",
		AllowedCalldataEnforcer:           "0xc2b0d624c1c4319760C96503BA27C347F3260f55",
		ExactCalldataEnforcer:             "0x99F2e9bF15ce5eC84685604836F71aB835DBBdED",
		TimestampEnforcer:                 "0x1046bb45C8d673d4ea75321280DB34899413c069",
		NonceEnforcer:                     "0xDE4f2FAC4B3D87A1d9953Ca5FC09FCa7F366254f",
		ValueLteEnforcer:                  "0x92Bf12322527cAA612fd31a0e810472BBB106A8F",
	}
	for name, hexAddr := range want {
		got := FrameworkAddress(name)
		if got.Checksum() != hexAddr {
			t.Errorf("FrameworkAddress(%q) = %s, want %s", name, got.Checksum(), hexAddr)
		}
		if !IsFrameworkContract(got) {
			t.Errorf("IsFrameworkContract(%s) = false", got)
		}
		if _, ok := FrameworkName(got); !ok {
			t.Errorf("FrameworkName(%s) not found", got)
		}
	}
	if !FrameworkAddress("UnknownContract").IsZero() {
		t.Fatal("unknown framework contract returned non-zero address")
	}
	if len(Framework()) != 13 {
		t.Fatalf("Framework() len = %d, want 13", len(Framework()))
	}
}

func TestAssetInfoAndVaultExclusionAddresses(t *testing.T) {
	sep, err := Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	assets := sep.Assets()
	if len(assets) != 4 || !assets[0].IsNative || assets[0].Symbol != "ETH" || assets[1].IsNative || assets[1].Symbol != "USDC" ||
		assets[2].Symbol != "WETH" || assets[3].Symbol != "LINK" {
		t.Fatalf("unexpected Sepolia Assets: %+v", assets)
	}

	excl := sep.VaultExclusionAddresses()
	usdc, _ := sep.BySymbol("USDC")
	if !slices.Contains(excl, usdc.Address) {
		t.Fatal("VaultExclusionAddresses missing Sepolia USDC")
	}
	for _, fc := range Framework() {
		if !slices.Contains(excl, fc.Address) {
			t.Errorf("VaultExclusionAddresses missing framework contract %s", fc.Name)
		}
	}
	for _, a := range excl {
		if a.IsZero() {
			t.Fatal("VaultExclusionAddresses contains zero address")
		}
	}
	// Exact count: 3 ERC-20 tokens on Sepolia + 13 framework contracts = 16 unique addresses.
	if len(excl) != 16 {
		t.Fatalf("len(VaultExclusionAddresses) = %d, want 16", len(excl))
	}
}

func TestStrictEIP55ChecksumAndReservedAddresses(t *testing.T) {
	// Strict EIP-55 accepts exact checksum and rejects all-lowercase or bad-case.
	good := "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"
	if _, err := ParseChecksumAddress(good); err != nil {
		t.Fatalf("ParseChecksumAddress(%s): %v", good, err)
	}
	if _, err := ParseChecksumAddress(strings.ToLower(good)); !errors.Is(err, core.ErrInvalidChecksum) {
		t.Fatalf("lowercase accepted: %v", err)
	}
	if _, err := ParseChecksumAddress("0x1c7d4B196Cb0C7B01d743Fbc6116a902379C7238"); !errors.Is(err, core.ErrInvalidChecksum) {
		t.Fatalf("bad checksum accepted: %v", err)
	}

	reserved := []string{
		"0x0000000000000000000000000000000000000000",
		"0x0000000000000000000000000000000000000001",
		"0x00000000000000000000000000000000000000ff",
		"0x000000000000000000000000000000000000ffff",
		"0xfffffffffffffffffffffffffffffffffffffffe",
		"0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02",
		"0x0000F90827F1C53a10cb7A02335B175320002935",
		"0x00000961Ef480Eb55e80D19ad83579A64c007002",
		"0x0000BBdDc7CE488642fb579F8B00f3a590007251",
	}
	for _, raw := range reserved {
		addr, err := core.ParseAddress(raw)
		if err != nil {
			t.Fatalf("ParseAddress(%s): %v", raw, err)
		}
		if !IsReserved(addr) {
			t.Errorf("IsReserved(%s) = false, want true", raw)
		}
	}

	normal, _ := core.ParseAddress("0x0000000000000000000000000000000000010000")
	if IsReserved(normal) {
		t.Error("0x...010000 unexpectedly marked reserved")
	}
}

func TestRejectInvalidLists(t *testing.T) {
	cases := []string{
		`{"chain_id":1,"tokens":[{"symbol":"ETH","decimals":18}]}`,
		`{"chain_id":31337,"tokens":[{"symbol":"ETH","decimals":18},{"symbol":"eth","decimals":18}]}`,
		`{"chain_id":31337,"tokens":[{"symbol":"ETH","decimals":18},{"symbol":"X","decimals":6,"address":"0x0000000000000000000000000000000000000001"}]}`,
		`{"chain_id":31337,"tokens":[{"symbol":"ETH","decimals":18,"extra":true}]}`,
		`{"chain_id":31337,"tokens":[{"symbol":"ETH","decimals":18},{"symbol":"BAD","decimals":6,"address":"0x1c7d4b196cb0c7b01d743fbc6116a902379c7238"}]}`,
		`{"chain_id":31337,"tokens":[{"symbol":"ETH","decimals":18},{"symbol":"DM","decimals":18,"address":"0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3"}]}`,
		`{"chain_id":31337,"tokens":[{"symbol":"USDC","decimals":6,"address":"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"}]}`,
		`{"chain_id":31337,"tokens":[{"symbol":"ETH","decimals":18,"funding_slot":0}]}`,
	}
	for _, input := range cases {
		if _, err := parse([]byte(input), core.Anvil); err == nil {
			t.Errorf("parse accepted invalid list: %s", input)
		}
	}
	sepoliaSlot := `{"chain_id":11155111,"tokens":[{"symbol":"ETH","decimals":18},{"symbol":"USDC","decimals":6,"address":"0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238","funding_slot":9}]}`
	if _, err := parse([]byte(sepoliaSlot), core.Sepolia); !errors.Is(err, ErrInvalidList) {
		t.Errorf("parse accepted a Sepolia funding slot: %v", err)
	}
}

func TestKnownERC20SelectorsAndTopics(t *testing.T) {
	keccak := func(sig string) []byte {
		h := sha3.NewLegacyKeccak256()
		_, _ = h.Write([]byte(sig))
		return h.Sum(nil)
	}
	if [4]byte(keccak("transfer(address,uint256)")[:4]) != SelectorTransfer {
		t.Fatal("SelectorTransfer mismatch")
	}
	if [4]byte(keccak("approve(address,uint256)")[:4]) != SelectorApprove {
		t.Fatal("SelectorApprove mismatch")
	}
	if [4]byte(keccak("transferFrom(address,address,uint256)")[:4]) != SelectorTransferFrom {
		t.Fatal("SelectorTransferFrom mismatch")
	}
	if [32]byte(keccak("Transfer(address,address,uint256)")) != TopicTransfer {
		t.Fatal("TopicTransfer mismatch")
	}
	if [32]byte(keccak("Approval(address,address,uint256)")) != TopicApproval {
		t.Fatal("TopicApproval mismatch")
	}
}
