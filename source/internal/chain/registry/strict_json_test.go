package registry

import (
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

// TestStrictJSONRefusesDuplicatesCaseAndTrailing holds both registry loaders to what
// encoding/json accepts silently: a repeated key keeps the last value and hides the first
// from validation, a key that differs only in case matches, and data after the document is
// ignored by a decoder that reads one value.
func TestStrictJSONRefusesDuplicatesCaseAndTrailing(t *testing.T) {
	tokens := fixtureTokens(t, core.Anvil)
	valid := fixtureProtocolsJSON(t, core.Anvil)
	change := func(old, new string) string {
		t.Helper()
		if strings.Count(valid, old) != 1 {
			t.Fatalf("mutation anchor %q must occur once", old)
		}
		return strings.Replace(valid, old, new, 1)
	}
	const otherAddress = "0x018008bfb33d285247A21d44E50697654f754e63"
	protocolCases := []struct{ name, doc, why string }{
		{"repeated chain_id, first is mainnet", change(`"chain_id": 31337,`, `"chain_id": 1, "chain_id": 31337,`), `repeated field "chain_id"`},
		{"repeated weth, first is garbage", change(`"weth": "0x`, `"weth": "not an address", "weth": "0x`), `repeated field "weth"`},
		{"repeated router, last would win", change(`"quoter_v2":`, `"router02": "`+otherAddress+`", "quoter_v2":`), `repeated field "router02"`},
		{"repeated uniswap_v3 object", change(`"uniswap_v3": {`, `"uniswap_v3": {"router02": "x", "quoter_v2": "y", "factory": "z", "fee_tiers": []}, "uniswap_v3": {`), `repeated field "uniswap_v3"`},
		{"repeated key inside a reserve", change(`"symbol": "USDC",`, `"symbol": "DAI", "symbol": "USDC",`), `repeated field "symbol"`},
		{"repeated lido key", change(`"wsteth":`, `"steth": "`+otherAddress+`", "wsteth":`), `repeated field "steth"`},
		{"case variant of chain_id", change(`"chain_id"`, `"Chain_ID"`), `unknown field "Chain_ID"`},
		{"upper-case weth key", change(`"weth": "0x`, `"WETH": "0x`), `unknown field "WETH"`},
		{"capitalised nested key", change(`"router02": "0x68`, `"Router02": "0x68`), `unknown field "Router02"`},
		{"capitalised key inside a reserve", change(`"a_token": "0x98`, `"A_Token": "0x98`), `unknown field "A_Token"`},
		{"unknown key", change(`"lido": {`, `"lido": {"unstaker": "x", `), `unknown field "unstaker"`},
		{"trailing object", valid + `{}`, "data after the document"},
		{"second document", valid + `{"chain_id": 1}`, "data after the document"},
		{"trailing garbage", valid + ` this is not JSON`, "data after the document"},
		{"object in place of the fee tier list", change(`[500, 3000, 100, 10000]`, `{"0": 500}`), "unexpected object"},
		{"list in place of an address", change(`"weth": "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"`, `"weth": ["0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2"]`), "unexpected array"},
	}
	for _, tc := range protocolCases {
		t.Run("protocols/"+tc.name, func(t *testing.T) {
			_, err := parseProtocols([]byte(tc.doc), tokens)
			if !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("err = %v, want ErrInvalidProtocols with %q", err, tc.why)
			}
		})
	}

	const validTokens = `{"chain_id": 31337, "tokens": [{"symbol":"ETH","decimals":18}]}`
	if _, err := parse([]byte(validTokens), core.Anvil); err != nil {
		t.Fatalf("valid token list refused: %v", err)
	}
	tokenCases := []struct{ name, doc, why string }{
		{"trailing object", validTokens + `{}`, "data after the document"},
		{"second document", validTokens + `{"chain_id": 1, "tokens": []}`, "data after the document"},
		{"trailing garbage", validTokens + ` this is not JSON`, "data after the document"},
		{"repeated chain_id, first is mainnet", `{"chain_id": 1, "chain_id": 31337, "tokens": [{"symbol":"ETH","decimals":18}]}`, `repeated field "chain_id"`},
		{"repeated tokens list", `{"chain_id": 31337, "tokens": [{"symbol":"ETH","decimals":18},{"symbol":"X","decimals":1,"address":"0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"}], "tokens": [{"symbol":"ETH","decimals":18}]}`, `repeated field "tokens"`},
		{"repeated key inside a token", `{"chain_id": 31337, "tokens": [{"symbol":"USDC","symbol":"ETH","decimals":18}]}`, `repeated field "symbol"`},
		{"case variant of chain_id", `{"Chain_ID": 31337, "tokens": [{"symbol":"ETH","decimals":18}]}`, `unknown field "Chain_ID"`},
		{"capitalised key inside a token", `{"chain_id": 31337, "tokens": [{"Symbol":"ETH","decimals":18}]}`, `unknown field "Symbol"`},
		{"unknown key", `{"chain_id": 31337, "tokens": [{"symbol":"ETH","decimals":18,"extra":true}]}`, `unknown field "extra"`},
	}
	for _, tc := range tokenCases {
		t.Run("tokens/"+tc.name, func(t *testing.T) {
			_, err := parse([]byte(tc.doc), core.Anvil)
			if !errors.Is(err, ErrInvalidList) || !strings.Contains(err.Error(), tc.why) {
				t.Fatalf("err = %v, want ErrInvalidList with %q", err, tc.why)
			}
		})
	}

	// The embedded token lists pass the same strict reader.
	for _, id := range []core.ChainID{core.Sepolia, core.Anvil} {
		if _, err := Load(id); err != nil {
			t.Fatalf("Load(%d): %v", id, err)
		}
	}
}
