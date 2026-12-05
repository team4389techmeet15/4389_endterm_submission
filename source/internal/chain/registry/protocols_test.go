package registry

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
)

var fixtureNames = map[core.ChainID]string{core.Anvil: "anvil", core.Sepolia: "sepolia"}

// fixtureTokens parses the token list fixture of a chain. The fixtures hold every token
// that the protocol fixtures name, so they test the parser apart from the embedded lists.
func fixtureTokens(t *testing.T, chainID core.ChainID) Registry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "tokens_"+fixtureNames[chainID]+".json"))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := parse(data, chainID)
	if err != nil {
		t.Fatalf("token fixture %d: %v", chainID, err)
	}
	return reg
}

func fixtureProtocolsJSON(t *testing.T, chainID core.ChainID) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "protocols_"+fixtureNames[chainID]+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func fixtureProtocols(t *testing.T, chainID core.ChainID) Protocols {
	t.Helper()
	p, err := parseProtocols([]byte(fixtureProtocolsJSON(t, chainID)), fixtureTokens(t, chainID))
	if err != nil {
		t.Fatalf("protocol fixture %d: %v", chainID, err)
	}
	return p
}

func TestParseProtocolsFixtures(t *testing.T) {
	p := fixtureProtocols(t, core.Anvil)
	if p.ChainID != core.Anvil || p.VerifiedAtBlock != 7 {
		t.Fatalf("chain=%d verified_at_block=%d", p.ChainID, p.VerifiedAtBlock)
	}
	if p.UniswapV3 == nil || p.UniswapV2 == nil || p.Aave == nil || p.Lido == nil || p.RocketPool == nil {
		t.Fatalf("missing protocol section: %+v", p)
	}
	for want, got := range map[string]core.Address{
		"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2": p.WETH,
		"0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45": p.UniswapV3.Router02,
		"0x61fFE014bA17989E743c5F6cB21bF9697530B21e": p.UniswapV3.QuoterV2,
		"0x1F98431c8aD98523631AE4a59f267346ea31F984": p.UniswapV3.Factory,
		"0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D": p.UniswapV2.Router02,
		"0x5C69bEe701ef814a2B6a3EDD4B1652CB9cc5aA6f": p.UniswapV2.Factory,
		"0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2": p.Aave.Pool,
		"0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84": p.Lido.StETH,
		"0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0": p.Lido.WstETH,
		"0x1d8f8f00cfa6758d7bE78336684788Fb0ee0Fa46": p.RocketPool.Storage,
		"0xDD3f50F8A6CafbE9b31a427582963f465E745AF8": p.RocketPool.DepositPool,
		"0xae78736Cd615f374D3085123A210448E74Fc6393": p.RocketPool.RETH,
		"0xeEeEEEeE14D718C2B47D9923Deab1335E144EeEe": p.ENSUniversalResolver,
	} {
		if got.Checksum() != want {
			t.Errorf("pinned contract = %s, want %s", got.Checksum(), want)
		}
	}
	if !slices.Equal(p.UniswapV3.FeeTiers, []uint32{500, 3000, 100, 10000}) {
		t.Fatalf("fee tiers = %v", p.UniswapV3.FeeTiers)
	}
	if !slices.Equal(p.UniswapV2.Pairs, [][2]string{{"WETH", "USDC"}, {"WETH", "DAI"}}) {
		t.Fatalf("v2 pairs = %v", p.UniswapV2.Pairs)
	}
	wantReserves := map[string]AaveReserve{
		"WETH": {mustChecksumAddress("0x4d5F47FA6A74757f35C14fD3a6Ef8E3C9BC514E8"), mustChecksumAddress("0xeA51d7853EEFb32b6ee06b1C12E6dcCA88Be0fFE"), true, 8100},
		"USDC": {mustChecksumAddress("0x98C23E9d8f34FEFb1B7BD6a91B7FF122F4e16F5c"), mustChecksumAddress("0x72E95b8931767C79bA4EeE721354d6E99a61D004"), true, 0},
	}
	if len(p.Aave.Reserves) != len(wantReserves) {
		t.Fatalf("reserves = %d, want %d", len(p.Aave.Reserves), len(wantReserves))
	}
	for symbol, want := range wantReserves {
		if got := p.Aave.Reserves[symbol]; got != want {
			t.Errorf("reserve %s = %+v, want %+v", symbol, got, want)
		}
	}

	s := fixtureProtocols(t, core.Sepolia)
	if s.UniswapV3 == nil || s.UniswapV2 == nil || s.Aave != nil || s.Lido != nil || s.RocketPool != nil || s.ENSUniversalResolver.IsZero() {
		t.Fatalf("sepolia fixture sections: %+v", s)
	}
	for chainID, addr := range map[core.ChainID]string{
		core.Anvil:   "0x5f4eC3Df9cbd43714FE2740f5E3616155c5b8419",
		core.Sepolia: "0x694AA1769357215DE4FAC081bf1f309aDC325306",
	} {
		want := PriceFeed{Address: mustChecksumAddress(addr), Decimals: 8, Description: "ETH / USD", Heartbeat: time.Hour}
		if got := fixtureProtocols(t, chainID).ETHUSD; got == nil || *got != want {
			t.Errorf("chain %d eth_usd_feed = %+v, want %+v", chainID, got, want)
		}
	}
}

func TestProtocolRoles(t *testing.T) {
	p := fixtureProtocols(t, core.Anvil)
	usdc := p.Aave.Reserves["USDC"]
	for _, tc := range []struct {
		name    string
		addr    core.Address
		role    Role
		hasRole bool
		spender string
	}{
		{"weth", p.WETH, RoleWETH, true, ""},
		{"swap router", p.UniswapV3.Router02, RoleUniswapV3Router, true, SpenderUniswapV3},
		{"v2 router", p.UniswapV2.Router02, RoleUniswapV2Router, true, SpenderUniswapV2},
		{"pool", p.Aave.Pool, RoleAavePool, true, SpenderAaveV3},
		{"steth", p.Lido.StETH, RoleStETH, true, ""},
		{"wsteth", p.Lido.WstETH, RoleWstETH, true, SpenderLidoWstETH},
		{"deposit pool", p.RocketPool.DepositPool, RoleRocketDepositPool, true, ""},
		{"quoter", p.UniswapV3.QuoterV2, "", false, ""},
		{"v3 factory", p.UniswapV3.Factory, "", false, ""},
		{"v2 factory", p.UniswapV2.Factory, "", false, ""},
		{"aToken", usdc.AToken, "", false, ""},
		{"debt token", usdc.VariableDebtToken, "", false, ""},
		{"rocket storage", p.RocketPool.Storage, "", false, ""},
		{"reth", p.RocketPool.RETH, "", false, ""},
		{"resolver", p.ENSUniversalResolver, "", false, ""},
		{"zero", core.Address{}, "", false, ""},
	} {
		role, ok := p.Role(tc.addr)
		if role != tc.role || ok != tc.hasRole {
			t.Errorf("Role(%s) = %q %v, want %q %v", tc.name, role, ok, tc.role, tc.hasRole)
		}
		name, ok := p.Spender(tc.addr)
		if name != tc.spender || ok != (tc.spender != "") {
			t.Errorf("Spender(%s) = %q %v, want %q", tc.name, name, ok, tc.spender)
		}
	}
	want := []core.Address{p.UniswapV3.Router02, p.UniswapV2.Router02, p.Aave.Pool, p.Lido.WstETH}
	if got := p.Spenders(); !slices.Equal(got, want) {
		t.Fatalf("Spenders() = %v, want %v", got, want)
	}

	// The zero value pins nothing.
	var empty Protocols
	if _, ok := empty.Role(core.Address{}); ok || len(empty.Spenders()) != 0 {
		t.Fatal("zero Protocols exposes a role or spender")
	}
	if _, ok := empty.Spender(core.Address{}); ok {
		t.Fatal("zero Protocols names a spender")
	}
}

func TestIsProtocolContract(t *testing.T) {
	p := fixtureProtocols(t, core.Anvil)
	tokens := fixtureTokens(t, core.Anvil)
	pinned := []core.Address{
		p.UniswapV3.Router02, p.UniswapV3.QuoterV2, p.UniswapV3.Factory, p.UniswapV2.Router02, p.UniswapV2.Factory,
		p.Aave.Pool, p.RocketPool.Storage, p.RocketPool.DepositPool, p.ENSUniversalResolver, p.ETHUSD.Address,
	}
	for _, reserve := range p.Aave.Reserves {
		pinned = append(pinned, reserve.AToken, reserve.VariableDebtToken)
	}
	for _, a := range pinned {
		if !p.IsProtocolContract(a) {
			t.Errorf("IsProtocolContract(%s) = false", a.Checksum())
		}
		if tokens.IsTokenContract(a) {
			t.Errorf("%s is a pinned contract and a listed token", a.Checksum())
		}
	}
	// Pinned tokens stay tokens.
	for _, tok := range tokens.Tokens() {
		if p.IsProtocolContract(tok.Address) {
			t.Errorf("listed token %s reported as a protocol contract", tok.Symbol)
		}
	}
	if p.IsProtocolContract(mustChecksumAddress("0x52908400098527886E0F7030069857D2E4169EE7")) ||
		(Protocols{}).IsProtocolContract(p.UniswapV3.Router02) {
		t.Fatal("an unpinned address reported as a protocol contract")
	}
}

func TestLoadProtocolsRefusesMainnet(t *testing.T) {
	if _, err := LoadProtocols(core.Mainnet); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("LoadProtocols(Mainnet) = %v, want ErrMainnetRefused", err)
	}
	if _, err := LoadProtocols(core.ChainID(137)); !errors.Is(err, core.ErrUnsupportedChain) {
		t.Fatalf("LoadProtocols(137) = %v, want ErrUnsupportedChain", err)
	}
	// A list for a refused chain is refused before it is read.
	if _, err := parseProtocols([]byte(fixtureProtocolsJSON(t, core.Anvil)), Registry{ChainID: core.Mainnet}); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("mainnet registry err = %v, want ErrMainnetRefused", err)
	}
}

func TestSepoliaListRefusesAave(t *testing.T) {
	tokens := fixtureTokens(t, core.Sepolia)
	base := fixtureProtocolsJSON(t, core.Sepolia)
	anchor := `"ens_universal_resolver"`
	for name, section := range map[string]string{
		"aave_v3":     `"aave_v3": {"pool": "0x6Ae43d3271ff6888e7Fc43Fd7321a503ff738951", "reserves": [{"symbol": "USDC", "a_token": "0x16dA4541aD1807f4443d92D26044C1147406EB80", "variable_debt_token": "0x36B5dE936eF1710E1d22EabE5231b28581a92ECc", "borrowing_enabled": true, "ltv_bps": 0}]},`,
		"lido":        `"lido": {"steth": "0x3e3FE7dBc6B4C189E7128855dD526361c49b40Af", "wsteth": "0xB82381A3fBD3FaFA77B3a7bE693342618240067b"},`,
		"rocket_pool": `"rocket_pool": {"storage": "0x1d8f8f00cfa6758d7bE78336684788Fb0ee0Fa46", "deposit_pool": "0xDD3f50F8A6CafbE9b31a427582963f465E745AF8", "reth": "0xae78736Cd615f374D3085123A210448E74Fc6393"},`,
	} {
		t.Run(name, func(t *testing.T) {
			doc := strings.Replace(base, anchor, section+anchor, 1)
			_, err := parseProtocols([]byte(doc), tokens)
			if !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), name+" is not allowed on chain 11155111") {
				t.Fatalf("err = %v, want ErrInvalidProtocols naming %s", err, name)
			}
		})
	}
}

func TestRoleIsUniquePerAddress(t *testing.T) {
	tokens := fixtureTokens(t, core.Anvil)
	base := fixtureProtocolsJSON(t, core.Anvil)
	const weth, depositPool = "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2", "0xDD3f50F8A6CafbE9b31a427582963f465E745AF8"
	doc := strings.Replace(base, `"deposit_pool": "`+depositPool, `"deposit_pool": "`+weth, 1)
	_, err := parseProtocols([]byte(doc), tokens)
	if !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), "duplicate address for rocket_pool.deposit_pool") {
		t.Fatalf("err = %v, want a duplicate deposit pool", err)
	}
}

func TestParseProtocolsRejectsInvalidLists(t *testing.T) {
	tokens := fixtureTokens(t, core.Anvil)
	valid := fixtureProtocolsJSON(t, core.Anvil)
	const (
		weth     = "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"
		usdc     = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
		router   = "0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45"
		quoter   = "0x61fFE014bA17989E743c5F6cB21bF9697530B21e"
		pool     = "0x87870Bca3F3fD6335C3F4ce8392D69350B4fA4E2"
		aToken   = "0x98C23E9d8f34FEFb1B7BD6a91B7FF122F4e16F5c"
		debt     = "0x72E95b8931767C79bA4EeE721354d6E99a61D004"
		steth    = "0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84"
		wsteth   = "0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0"
		reth     = "0xae78736Cd615f374D3085123A210448E74Fc6393"
		storage  = "0x1d8f8f00cfa6758d7bE78336684788Fb0ee0Fa46"
		resolver = "0xeEeEEEeE14D718C2B47D9923Deab1335E144EeEe"
		v2router = "0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D"
		feed     = "0x5f4eC3Df9cbd43714FE2740f5E3616155c5b8419"
	)
	// Each case changes one thing in the valid list. why is a fragment of the expected
	// refusal, so a case cannot pass for an unrelated reason.
	cases := []struct {
		name     string
		old, new string
		why      string
	}{
		{"wrong chain", `"chain_id": 31337`, `"chain_id": 11155111`, "chain or verification block"},
		{"mainnet chain", `"chain_id": 31337`, `"chain_id": 1`, "chain or verification block"},
		{"no verification block", `"verified_at_block": 7`, `"verified_at_block": 0`, "chain or verification block"},
		{"unknown field", `"verified_at_block": 7,`, `"verified_at_block": 7, "owner": "x",`, `unknown field "owner"`},
		{"v1 router key", `"router02": "` + router, `"router": "` + router, `unknown field "router"`},
		{"unknown reserve field", `"ltv_bps": 0}`, `"ltv_bps": 0, "stable_debt_token": "x"}`, `unknown field "stable_debt_token"`},
		{"data after list", "\n}\n", "\n} {}\n", "data after the document"},
		{"lowercase weth", `"weth": "` + weth, `"weth": "` + strings.ToLower(weth), "invalid EIP-55 address for weth"},
		{"weth is another token", `"weth": "` + weth, `"weth": "` + usdc, "not the listed WETH token"},
		{"lowercase router", router, strings.ToLower(router), "invalid EIP-55 address for uniswap_v3.router02"},
		{"miscased pool", pool, "0x87870bca3F3fD6335C3F4ce8392D69350B4fA4E2", "invalid EIP-55 address for aave_v3.pool"},
		{"router equals pool", router, pool, "duplicate address for aave_v3.pool"},
		{"quoter equals router", quoter, router, "duplicate address for uniswap_v3.quoter_v2"},
		{"router is a listed token", router, usdc, "uniswap_v3.router02 is a listed token"},
		{"v2 router is a listed token", v2router, usdc, "uniswap_v2.router02 is a listed token"},
		{"pool is a listed token", pool, usdc, "aave_v3.pool is a listed token"},
		{"resolver is a listed token", resolver, usdc, "ens_universal_resolver is a listed token"},
		{"storage is a listed token", storage, usdc, "rocket_pool.storage is a listed token"},
		{"zero router", router, "0x0000000000000000000000000000000000000000", "reserved or duplicate address for uniswap_v3.router02"},
		{"reserved pool", pool, "0x0000000000000000000000000000000000000001", "reserved or duplicate address for aave_v3.pool"},
		{"framework contract as pool", pool, "0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3", "reserved or duplicate address for aave_v3.pool"},
		{"aToken is the underlying", aToken, usdc, "USDC.a_token is a listed token"},
		{"aToken equals debt token", aToken, debt, "duplicate address for USDC.variable_debt_token"},
		{"steth is not the listed stETH", `"steth": "` + steth, `"steth": "` + usdc, "lido.steth is not the listed stETH token"},
		{"wsteth is not the listed wstETH", `"wsteth": "` + wsteth, `"wsteth": "` + usdc, "lido.wsteth is not the listed wstETH token"},
		{"reth is not the listed rETH", `"reth": "` + reth, `"reth": "` + usdc, "rocket_pool.reth is not the listed rETH token"},
		{"no fee tiers", `[500, 3000, 100, 10000]`, `[]`, "needs 1 to 8 fee tiers"},
		{"zero fee tier", `[500, 3000, 100, 10000]`, `[500, 0]`, "fee tier 0"},
		{"duplicate fee tier", `[500, 3000, 100, 10000]`, `[500, 500]`, "fee tier 500"},
		{"fee tier at uniswap bound", `[500, 3000, 100, 10000]`, `[500, 1000000]`, "fee tier 1000000"},
		{"too many fee tiers", `[500, 3000, 100, 10000]`, `[1, 2, 3, 4, 5, 6, 7, 8, 9]`, "needs 1 to 8 fee tiers"},
		{"negative fee tier", `[500, 3000, 100, 10000]`, `[500, -1]`, "cannot unmarshal number -1"},
		{"no v2 pairs", `[["WETH", "USDC"], ["WETH", "DAI"]]`, `[]`, "uniswap_v2 needs 1 to 16 pairs"},
		{"short v2 pair", `["WETH", "DAI"]`, `["WETH"]`, `invalid uniswap_v2 pair ["WETH"]`},
		{"long v2 pair", `["WETH", "DAI"]`, `["WETH", "DAI", "USDC"]`, `invalid uniswap_v2 pair ["WETH" "DAI" "USDC"]`},
		{"v2 pair of one token", `["WETH", "DAI"]`, `["DAI", "DAI"]`, `invalid uniswap_v2 pair ["DAI" "DAI"]`},
		{"v2 pair with native ETH", `["WETH", "DAI"]`, `["ETH", "DAI"]`, `invalid uniswap_v2 pair ["ETH" "DAI"]`},
		{"v2 pair with an unlisted token", `["WETH", "DAI"]`, `["WETH", "FRAX"]`, `invalid uniswap_v2 pair ["WETH" "FRAX"]`},
		{"v2 pair not canonical", `["WETH", "DAI"]`, `["weth", "DAI"]`, `invalid uniswap_v2 pair ["weth" "DAI"]`},
		{"v2 pair repeated", `["WETH", "DAI"]`, `["USDC", "WETH"]`, `duplicate uniswap_v2 pair ["USDC" "WETH"]`},
		{"unlisted reserve symbol", `"symbol": "USDC"`, `"symbol": "FRAX"`, `reserve "FRAX" is not a listed ERC-20 symbol`},
		{"native reserve symbol", `"symbol": "USDC"`, `"symbol": "ETH"`, `reserve "ETH" is not a listed ERC-20 symbol`},
		{"ltv over 100 percent", `"ltv_bps": 0`, `"ltv_bps": 10001`, "ltv_bps over 10000"},
		{"duplicate reserve", `"symbol": "USDC"`, `"symbol": "WETH"`, `duplicate reserve "WETH"`},
		{"lido without wsteth", `"wsteth": "` + wsteth + `"`, `"wsteth": ""`, "invalid EIP-55 address for lido.wsteth"},
		{"lowercase feed", `"address": "` + feed, `"address": "` + strings.ToLower(feed), "invalid EIP-55 address for eth_usd_feed.address"},
		{"feed is a listed token", `"address": "` + feed, `"address": "` + usdc, "eth_usd_feed.address is a listed token"},
		{"feed equals resolver", `"address": "` + feed, `"address": "` + resolver, "duplicate address for eth_usd_feed.address"},
		{"zero feed", `"address": "` + feed, `"address": "0x0000000000000000000000000000000000000000`, "reserved or duplicate address for eth_usd_feed.address"},
		{"feed without decimals", `"decimals": 8`, `"decimals": 0`, "eth_usd_feed.decimals must be 1 to 18"},
		{"feed decimals over 18", `"decimals": 8`, `"decimals": 19`, "eth_usd_feed.decimals must be 1 to 18"},
		{"feed decimals over a byte", `"decimals": 8`, `"decimals": 256`, "cannot unmarshal number 256"},
		{"feed without description", `"description": "ETH / USD"`, `"description": ""`, "eth_usd_feed.description must be 1 to 64"},
		{"feed description with a control character", `"description": "ETH / USD"`, `"description": "ETH / USD\n"`, "eth_usd_feed.description must be 1 to 64"},
		{"feed description too long", `"description": "ETH / USD"`, `"description": "` + strings.Repeat("E", 65) + `"`, "eth_usd_feed.description must be 1 to 64"},
		{"feed without heartbeat", `"heartbeat_seconds": 3600`, `"heartbeat_seconds": 0`, "eth_usd_feed.heartbeat_seconds must be 1 to 86400"},
		{"feed heartbeat over a day", `"heartbeat_seconds": 3600`, `"heartbeat_seconds": 86401`, "eth_usd_feed.heartbeat_seconds must be 1 to 86400"},
		{"negative feed heartbeat", `"heartbeat_seconds": 3600`, `"heartbeat_seconds": -1`, "cannot unmarshal number -1"},
		{"unknown feed field", `"heartbeat_seconds": 3600`, `"heartbeat_seconds": 3600, "pair": "ETH/USD"`, `unknown field "pair"`},
		{"feed heartbeat in another key", `"heartbeat_seconds": 3600`, `"heartbeat": 3600`, `unknown field "heartbeat"`},
		{"repeated feed field", `"decimals": 8`, `"decimals": 8, "decimals": 8`, `repeated field "decimals"`},
		{"feed key in another case", `"eth_usd_feed"`, `"ETH_USD_feed"`, `unknown field "ETH_USD_feed"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Count(valid, tc.old) != 1 {
				t.Fatalf("mutation anchor %q must occur once", tc.old)
			}
			changed := strings.Replace(valid, tc.old, tc.new, 1)
			_, err := parseProtocols([]byte(changed), tokens)
			if !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("err = %v, want ErrInvalidProtocols with %q", err, tc.why)
			}
		})
	}
}

func TestParseProtocolsOptionalSections(t *testing.T) {
	tokens := fixtureTokens(t, core.Anvil)
	p, err := parseProtocols([]byte(`{"chain_id":31337,"verified_at_block":7,"weth":"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"}`), tokens)
	if err != nil {
		t.Fatalf("weth-only list refused: %v", err)
	}
	if p.UniswapV3 != nil || p.UniswapV2 != nil || p.Aave != nil || p.Lido != nil || p.RocketPool != nil || !p.ENSUniversalResolver.IsZero() || p.ETHUSD != nil {
		t.Fatalf("weth-only list = %+v", p)
	}
	if role, ok := p.Role(p.WETH); !ok || role != RoleWETH {
		t.Fatalf("Role(WETH) = %q %v", role, ok)
	}
	if len(p.Spenders()) != 0 {
		t.Fatalf("weth-only list has spenders %v", p.Spenders())
	}
}

func TestEmbeddedListsParse(t *testing.T) {
	anvil, err := LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatalf("LoadProtocols(Anvil): %v", err)
	}
	if anvil.VerifiedAtBlock == 0 || anvil.UniswapV3 == nil || anvil.Aave == nil || anvil.Lido == nil ||
		anvil.RocketPool == nil || anvil.ENSUniversalResolver.IsZero() {
		t.Fatalf("the 31337 list misses a section: %+v", anvil)
	}
	for _, a := range []core.Address{anvil.WETH, anvil.UniswapV3.Router02, anvil.Aave.Pool, anvil.Lido.StETH, anvil.Lido.WstETH, anvil.RocketPool.DepositPool} {
		if _, ok := anvil.Role(a); !ok {
			t.Errorf("the 31337 list has no role for %s", a.Checksum())
		}
	}
	if anvil.UniswapV2 != nil {
		if _, ok := anvil.Role(anvil.UniswapV2.Router02); !ok {
			t.Error("the 31337 V2 router has no role")
		}
	}

	sepolia, err := LoadProtocols(core.Sepolia)
	if err != nil {
		t.Fatalf("LoadProtocols(Sepolia): %v", err)
	}
	if sepolia.VerifiedAtBlock == 0 || sepolia.WETH.IsZero() || sepolia.UniswapV3 == nil ||
		sepolia.UniswapV3.Router02.IsZero() || sepolia.UniswapV3.QuoterV2.IsZero() || sepolia.ENSUniversalResolver.IsZero() {
		t.Fatalf("the Sepolia list misses WETH, SwapRouter02, QuoterV2 or the resolver: %+v", sepolia)
	}
	if sepolia.Aave != nil || sepolia.Lido != nil || sepolia.RocketPool != nil {
		t.Fatalf("the Sepolia list holds a fork-only section: %+v", sepolia)
	}
	for _, id := range []core.ChainID{core.Anvil, core.Sepolia} {
		reg, err := Load(id)
		if err != nil {
			t.Fatalf("Load(%d): %v", id, err)
		}
		if _, ok := reg.BySymbol("WETH"); !ok {
			t.Errorf("token list %d has no WETH", id)
		}
	}
}

// TestEmbeddedAddressesMatchSources compares the recorded lists with the published
// addresses that docs/design/chain.md, sections 5.1, 5.3 and 5.13, cites.
func TestEmbeddedAddressesMatchSources(t *testing.T) {
	anvil, err := LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sepolia, err := LoadProtocols(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	anvilTokens, err := Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	sepoliaTokens, err := Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	token := func(reg Registry, symbol string) core.Address {
		tok, ok := reg.BySymbol(symbol)
		if !ok {
			t.Fatalf("token list %d has no %s", reg.ChainID, symbol)
		}
		return tok.Address
	}
	if anvil.UniswapV2 == nil || sepolia.UniswapV2 == nil {
		t.Fatal("a list has no Uniswap V2 section")
	}
	for want, got := range map[string]core.Address{
		// Chain 31337, a copy of mainnet.
		"0x68b3465833fb72A70ecDF485E0e4C7bD8665Fc45": anvil.UniswapV3.Router02,
		"0x61fFE014bA17989E743c5F6cB21bF9697530B21e": anvil.UniswapV3.QuoterV2,
		"0x1F98431c8aD98523631AE4a59f267346ea31F984": anvil.UniswapV3.Factory,
		"0x7a250d5630B4cF539739dF2C5dAcb4c659F2488D": anvil.UniswapV2.Router02,
		"0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84": anvil.Lido.StETH,
		"0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0": anvil.Lido.WstETH,
		"0xae78736Cd615f374D3085123A210448E74Fc6393": anvil.RocketPool.RETH,
		"0x1d8f8f00cfa6758d7bE78336684788Fb0ee0Fa46": anvil.RocketPool.Storage,
		"0xeEeEEEeE14D718C2B47D9923Deab1335E144EeEe": anvil.ENSUniversalResolver,
		"0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2": anvil.WETH,
	} {
		if got.Checksum() != want {
			t.Errorf("31337: pinned %s, want %s", got.Checksum(), want)
		}
	}
	for want, got := range map[string]core.Address{
		"0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E": sepolia.UniswapV3.Router02,
		"0xEd1f6473345F45b75F8179591dd5bA1888cf2FB3": sepolia.UniswapV3.QuoterV2,
		"0x0227628f3F023bb0B980b67D528571c95c6DaC1c": sepolia.UniswapV3.Factory,
		"0xeE567Fe1712Faf6149d80dA1E6934E354124CfE3": sepolia.UniswapV2.Router02,
		"0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14": sepolia.WETH,
		"0x779877A7B0D9E8603169DdbD7836e478b4624789": token(sepoliaTokens, "LINK"),
		"0xeEeEEEeE14D718C2B47D9923Deab1335E144EeEe": sepolia.ENSUniversalResolver,
	} {
		if got.Checksum() != want {
			t.Errorf("Sepolia: pinned %s, want %s", got.Checksum(), want)
		}
	}
	if token(anvilTokens, "stETH") != anvil.Lido.StETH || token(anvilTokens, "wstETH") != anvil.Lido.WstETH ||
		token(anvilTokens, "rETH") != anvil.RocketPool.RETH || token(sepoliaTokens, "WETH") != sepolia.WETH {
		t.Fatal("a pinned token is not the listed token of its symbol")
	}
	// Each list pins the Chainlink ETH/USD proxy of its source chain: mainnet for the copy.
	for chainID, tc := range map[core.ChainID]struct {
		p    Protocols
		addr string
	}{
		core.Anvil:   {anvil, "0x5f4eC3Df9cbd43714FE2740f5E3616155c5b8419"},
		core.Sepolia: {sepolia, "0x694AA1769357215DE4FAC081bf1f309aDC325306"},
	} {
		want := PriceFeed{Address: mustChecksumAddress(tc.addr), Decimals: 8, Description: "ETH / USD", Heartbeat: time.Hour}
		if tc.p.ETHUSD == nil || *tc.p.ETHUSD != want {
			t.Errorf("chain %d: eth_usd_feed %+v, want %+v", chainID, tc.p.ETHUSD, want)
		}
	}
	if _, ok := anvilTokens.BySymbol("TST"); ok {
		t.Fatal("the 31337 list still names the local test token")
	}
	if tok := token(anvilTokens, "USDC"); tok.Checksum() != "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48" {
		t.Fatalf("31337 USDC is %s, not the mainnet USDC", tok.Checksum())
	}
}

// The token list's symbol must match the pin's symbol exactly: a list that names WETH
// "Weth" at the WETH address is refused, although the symbol lookup ignores case.
func TestParseProtocolsNeedsTheExactTokenSymbol(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "tokens_"+fixtureNames[core.Anvil]+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), `"symbol": "WETH"`) != 1 {
		t.Fatal("the token fixture must name WETH once")
	}
	tokens, err := parse([]byte(strings.Replace(string(data), `"symbol": "WETH"`, `"symbol": "Weth"`, 1)), core.Anvil)
	if err != nil {
		t.Fatalf("token list with Weth: %v", err)
	}
	if _, err := parseProtocols([]byte(fixtureProtocolsJSON(t, core.Anvil)), tokens); !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), "not the listed WETH token") {
		t.Fatalf("err = %v, want the WETH pin refused", err)
	}
}

// The flash section (DA-107) parses only on Sepolia with Uniswap V3, pins three distinct
// contracts that are not tokens, and takes only the canonical CREATE2 deployer, which gets
// the deployer role. The embedded list holds the values internal/flash held before.
func TestParseProtocolsFlashSection(t *testing.T) {
	const (
		vault     = "0xBA12222222228d8Ba445958a75a0704d566BF2C8"
		collector = "0xce88686553686DA562CE7Cea497CE749DA109f9F"
		deployer  = "0x4e59b44847b379578588920cA78FbF26c0B4956C"
		usdc      = "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"
	)
	tokens := fixtureTokens(t, core.Sepolia)
	base := fixtureProtocolsJSON(t, core.Sepolia)
	anchor := `"ens_universal_resolver"`
	section := `"flash": {"balancer_vault": "` + vault + `", "balancer_fees_collector": "` + collector + `", "create2_deployer": "` + deployer + `"},`
	valid := strings.Replace(base, anchor, section+anchor, 1)
	p, err := parseProtocols([]byte(valid), tokens)
	if err != nil || p.Flash == nil || p.Flash.BalancerVault.Checksum() != vault || p.Flash.BalancerFeesCollector.Checksum() != collector || p.Flash.Create2Deployer != CREATE2Deployer {
		t.Fatalf("flash = %+v, %v", p.Flash, err)
	}
	if role, ok := p.Role(CREATE2Deployer); !ok || role != RoleFlashDeployer {
		t.Fatalf("deployer role = %q, %v", role, ok)
	}
	if !p.IsProtocolContract(p.Flash.BalancerVault) || !p.IsProtocolContract(p.Flash.BalancerFeesCollector) || !p.IsProtocolContract(CREATE2Deployer) {
		t.Fatal("a flash contract is not a protocol contract")
	}
	for _, tc := range []struct{ name, old, new, why string }{
		{"other deployer", deployer, collector, "duplicate address for flash.create2_deployer"},
		{"non-canonical deployer", deployer, "0x7F20f61b1f09b08D970938F6fa563634d65c4EeB", "reserved or duplicate address for flash.create2_deployer"},
		{"lowercase vault", vault, strings.ToLower(vault), "invalid EIP-55 address for flash.balancer_vault"},
		{"vault is a token", vault, usdc, "flash.balancer_vault is a listed token"},
		{"no collector", `"balancer_fees_collector": "` + collector + `", `, "", "invalid EIP-55 address for flash.balancer_fees_collector"},
		{"unknown field", `"balancer_vault"`, `"pool": "x", "balancer_vault"`, `unknown field "pool"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseProtocols([]byte(strings.Replace(valid, tc.old, tc.new, 1)), tokens)
			if !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("err = %v, want %q", err, tc.why)
			}
		})
	}
	// A canonical-deployer check that does not rely on the framework list: another
	// contract that passes every other rule is refused by name.
	other := strings.Replace(valid, deployer, "0x1111111111111111111111111111111111111111", 1)
	if _, err := parseProtocols([]byte(other), tokens); !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), "not the canonical CREATE2 deployer") {
		t.Fatalf("other deployer: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(valid), &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "uniswap_v3")
	noV3, _ := json.Marshal(doc)
	if _, err := parseProtocols(noV3, tokens); !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), "with uniswap_v3 only") {
		t.Fatalf("flash without uniswap_v3: %v", err)
	}
	anvilDoc := strings.Replace(fixtureProtocolsJSON(t, core.Anvil), anchor, section+anchor, 1)
	if _, err := parseProtocols([]byte(anvilDoc), fixtureTokens(t, core.Anvil)); !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), "flash is allowed on chain 11155111") {
		t.Fatalf("flash on 31337: %v", err)
	}
	embedded, err := LoadProtocols(core.Sepolia)
	if err != nil || embedded.Flash == nil || embedded.Flash.BalancerVault.Checksum() != vault || embedded.Flash.BalancerFeesCollector.Checksum() != collector {
		t.Fatalf("embedded Sepolia flash = %+v, %v", embedded.Flash, err)
	}
}
