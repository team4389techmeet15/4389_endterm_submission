package read

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
)

// tokenChain answers a start check. Tokens whose address is in noCode have no
// code; every other token has code and its listed decimals.
func tokenChain(t *testing.T, chainHex, fixture string, reg registry.Registry, noCode map[string]bool) *dispatchCaller {
	t.Helper()
	block, _ := loadFixtureBlockResult(t, fixture)
	return &dispatchCaller{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"` + chainHex + `"`), nil
		case "eth_getBlockByNumber":
			return block, nil
		case "eth_getCode":
			if noCode[args[0].(string)] {
				return json.RawMessage(`"0x"`), nil
			}
			return json.RawMessage(`"0x6000"`), nil
		case "eth_call":
			to := args[0].(map[string]any)["to"].(string)
			for _, tok := range reg.Tokens() {
				if strings.EqualFold(tok.Address.LowerHex(), to) {
					return json.RawMessage(`"0x` + strings.Repeat("0", 62) + hexByte(tok.Decimals) + `"`), nil
				}
			}
			return nil, &rpc.RemoteError{Code: 3}
		}
		return nil, &rpc.RemoteError{Code: -32601}
	}}
}

func hexByte(b uint8) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[b>>4], digits[b&0xf]})
}

func TestStartCheckSkipsUndeployedTokensOnlyOnAnvil(t *testing.T) {
	ctx := context.Background()
	anvil, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	noCode := map[string]bool{}
	var listed []string
	for _, tok := range anvil.Tokens() {
		if !tok.IsNative() {
			noCode[tok.Address.LowerHex()] = true
			listed = append(listed, tok.Symbol)
		}
	}
	if len(listed) == 0 {
		t.Fatal("the 31337 list has no token to skip")
	}

	// A plain chain 31337 holds none of the listed token contracts.
	reader, err := NewReader(tokenChain(t, "0x7a69", "anvil-amsterdam-block.json", anvil, noCode), core.Anvil, ProfileOptions{SkipUndeployedTokens: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.StartCheck(ctx, anvil); err != nil {
		t.Fatalf("StartCheck on 31337 with no token code = %v, want success", err)
	}
	var absent []string
	for _, tok := range reader.AbsentTokens() {
		absent = append(absent, tok.Symbol)
	}
	if !slices.Equal(absent, listed) {
		t.Fatalf("absent tokens = %v, want every listed token %v", absent, listed)
	}

	// A token with code is still checked, and a later check sees it again.
	delete(noCode, anvil.Tokens()[1].Address.LowerHex())
	reader2, err := NewReader(tokenChain(t, "0x7a69", "anvil-amsterdam-block.json", anvil, noCode), core.Anvil, ProfileOptions{SkipUndeployedTokens: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader2.StartCheck(ctx, anvil); err != nil {
		t.Fatal(err)
	}
	if got := reader2.AbsentTokens(); len(got) != len(listed)-1 || slices.Contains(got, anvil.Tokens()[1]) {
		t.Fatalf("absent tokens with one deployed = %v", got)
	}

	// Without the option, 31337 keeps refusing a token with no code.
	strict, err := NewReader(tokenChain(t, "0x7a69", "anvil-amsterdam-block.json", anvil, noCode), core.Anvil, ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strict.StartCheck(ctx, anvil); !errors.Is(err, ErrToken) {
		t.Fatalf("StartCheck on 31337 without the option = %v, want ErrToken", err)
	}

	// Sepolia never skips a token, even with the option set.
	sepolia, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	var one []registry.Token
	for _, tok := range sepolia.Tokens() {
		if !tok.IsNative() {
			one = append(one, tok)
		}
	}
	if len(one) == 0 {
		t.Fatal("the Sepolia list has no token")
	}
	sepoliaReader, err := NewReader(tokenChain(t, "0xaa36a7", "sepolia-block-12055580.json", sepolia, map[string]bool{one[0].Address.LowerHex(): true}), core.Sepolia, ProfileOptions{SkipUndeployedTokens: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sepoliaReader.StartCheck(ctx, sepolia); !errors.Is(err, ErrToken) {
		t.Fatalf("StartCheck on Sepolia with a token without code = %v, want ErrToken", err)
	}
	if got := sepoliaReader.AbsentTokens(); len(got) != 0 {
		t.Fatalf("Sepolia absent tokens = %v, want none", got)
	}
}
