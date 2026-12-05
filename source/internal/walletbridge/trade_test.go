package walletbridge

import (
	"encoding/hex"
	"errors"
	"testing"

	"accesslayer/internal/core"
)

// Reference calldata produced with Foundry cast 1.5.1 on 2026-11-26.
const (
	tradeGoldenETHIn   = "5ae401dc000000000000000000000000000000000000000000000000000000006955b900000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000040000000000000000000000000000000000000000000000000000000000000016000000000000000000000000000000000000000000000000000000000000000e404e45aaf000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b140000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c723800000000000000000000000000000000000000000000000000000000000001f400000000000000000000000090f79bf6eb2c4f870365e785982e1f101e93b906000000000000000000000000000000000000000000000000002386f26fc10000000000000000000000000000000000000000000000000000000000001a862940000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000412210e8a00000000000000000000000000000000000000000000000000000000"
	tradeGoldenETHOut  = "5ae401dc000000000000000000000000000000000000000000000000000000006955b900000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000040000000000000000000000000000000000000000000000000000000000000016000000000000000000000000000000000000000000000000000000000000000e404e45aaf0000000000000000000000001c7d4b196cb0c7b01d743fbc6116a902379c7238000000000000000000000000fff9976782d46cc05630d1f6ebab18b2324d6b140000000000000000000000000000000000000000000000000000000000000bb800000000000000000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000005f5e1000000000000000000000000000000000000000000000000000007cd1f6a87be40000000000000000000000000000000000000126913a23d15be7dd9292c174e2e00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004449404b7c0000000000000000000000000000000000000000000000000007cd1f6a87be4000000000000000000000000090f79bf6eb2c4f870365e785982e1f101e93b90600000000000000000000000000000000000000000000000000000000"
	tradeGoldenApprove = "095ea7b30000000000000000000000003bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e0000000000000000000000000000000000000000000000000000000005f5e100"

	tradeUser   = "0x90F79bf6EB2c4f870365E785982E1f101E93b906"
	tradeRouter = "0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E"
	tradeWETH   = "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14"
	tradeUSDC   = "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"
)

func hexData(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func units(t *testing.T, s string) core.Units {
	t.Helper()
	u, err := core.ParseUnits(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func buyRequest(t *testing.T) SignTxRequest {
	return SignTxRequest{
		From: tradeUser, To: tradeRouter, ChainID: core.Sepolia, ValueWei: units(t, "10000000000000000"),
		Data: hexData(t, tradeGoldenETHIn),
		Summary: CallSummary{
			Kind: "trade", Asset: "ETH", Amount: "10000000000000000", Token: tradeWETH, Decimals: 18, Recipient: tradeUser,
			AssetOut: "USDC", TokenOut: tradeUSDC, MinOut: "445000000", DecimalsOut: 6, Spender: tradeRouter,
		},
	}
}

func sellRequest(t *testing.T) SendBatchRequest {
	return SendBatchRequest{
		From: tradeUser, ChainID: core.Sepolia,
		Calls: []BatchCallSpec{
			{To: tradeUSDC, ValueWei: units(t, "0"), Data: hexData(t, tradeGoldenApprove), Summary: CallSummary{
				Kind: "approve", Asset: "USDC", Amount: "100000000", Token: tradeUSDC, Decimals: 6, Spender: tradeRouter,
			}},
			{To: tradeRouter, ValueWei: units(t, "0"), Data: hexData(t, tradeGoldenETHOut), Summary: CallSummary{
				Kind: "trade", Asset: "USDC", Amount: "100000000", Token: tradeUSDC, Decimals: 6, Recipient: tradeUser,
				AssetOut: "ETH", TokenOut: tradeWETH, MinOut: "2195859651935808", DecimalsOut: 18, Spender: tradeRouter,
			}},
		},
	}
}

func TestTradeSignTxAccepted(t *testing.T) {
	_, s, err := validateSignTxRequest(buyRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	if s.Summary.Kind != "trade" || s.Summary.MinOut != "445000000" || s.Summary.Recipient != tradeUser || s.ValueHex != "0x2386f26fc10000" {
		t.Errorf("session = %+v", s)
	}
}

func TestTradeBatchAccepted(t *testing.T) {
	_, s, err := validateSendBatchRequest(sellRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Calls) != 2 || s.Calls[0].Summary.Kind != "approve" || s.Calls[1].Summary.AssetOut != "ETH" {
		t.Errorf("session = %+v", s)
	}
}

func TestTradeSignTxRefusals(t *testing.T) {
	cases := map[string]func(r *SignTxRequest){
		"recipient not the trader": func(r *SignTxRequest) { r.Summary.Recipient = tradeRouter },
		"lower minimum shown":      func(r *SignTxRequest) { r.Summary.MinOut = "1" },
		"value differs":            func(r *SignTxRequest) { r.ValueWei = units(t, "1") },
		"target not the router":    func(r *SignTxRequest) { r.To = tradeUSDC },
		"wrong output token":       func(r *SignTxRequest) { r.Summary.TokenOut = tradeWETH },
		"router is the trader":     func(r *SignTxRequest) { r.Summary.Spender = tradeUser; r.To = tradeUser },
		"token trade alone":        func(r *SignTxRequest) { r.Summary.Asset, r.Summary.Token = "USDC", tradeUSDC },
		"tampered calldata":        func(r *SignTxRequest) { r.Data = append(append([]byte{}, r.Data...), 0) },
	}
	for name, mutate := range cases {
		r := buyRequest(t)
		mutate(&r)
		if _, _, err := validateSignTxRequest(r); !errors.Is(err, ErrInvalidSignRequest) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// A bare approval is signed on its own only as a standing allowance to the chain's
	// pinned SwapRouter02 (DA-104), and a token-in trade alone only through that router.
	b := sellRequest(t)
	approve := SignTxRequest{From: tradeUser, To: b.Calls[0].To, ChainID: core.Sepolia, ValueWei: b.Calls[0].ValueWei, Data: b.Calls[0].Data, Summary: b.Calls[0].Summary}
	trade := SignTxRequest{From: tradeUser, To: b.Calls[1].To, ChainID: core.Sepolia, ValueWei: b.Calls[1].ValueWei, Data: b.Calls[1].Data, Summary: b.Calls[1].Summary}
	pinned := pinnedTradeRouter(core.Sepolia, approve.Summary.Spender)
	_, _, aErr := validateSignTxRequest(approve)
	_, _, tErr := validateSignTxRequest(trade)
	if pinned && (aErr != nil || tErr != nil) {
		t.Errorf("standing allowance to the pinned router: approve %v, trade %v", aErr, tErr)
	}
	if !pinned && (!errors.Is(aErr, ErrInvalidSignRequest) || !errors.Is(tErr, ErrInvalidSignRequest)) {
		t.Errorf("bare approval to an unpinned router: approve %v, trade %v", aErr, tErr)
	}
	other := approve
	other.Summary.Spender = tradeWETH
	if _, _, err := validateSignTxRequest(other); !errors.Is(err, ErrInvalidSignRequest) {
		t.Errorf("bare approval to another spender: err = %v", err)
	}
}

func TestTradeBatchRefusals(t *testing.T) {
	cases := map[string]func(r *SendBatchRequest){
		"swapped order":          func(r *SendBatchRequest) { r.Calls[0], r.Calls[1] = r.Calls[1], r.Calls[0] },
		"approval amount shown":  func(r *SendBatchRequest) { r.Calls[0].Summary.Amount = "100000001" },
		"approval spender shown": func(r *SendBatchRequest) { r.Calls[0].Summary.Spender = tradeWETH },
		"approval with ETH":      func(r *SendBatchRequest) { r.Calls[0].ValueWei = units(t, "1") },
		"ETH out not unwrapped":  func(r *SendBatchRequest) { r.Calls[1].Summary.AssetOut = "WETH" },
		"trade with a payment": func(r *SendBatchRequest) {
			r.Calls[0] = BatchCallSpec{To: tradeUSDC, ValueWei: units(t, "0"), Data: hexData(t, "a9059cbb000000000000000000000000"+"3bfa4769fb09eefc5a80d6e87c3b9c650f7ae48e"+"0000000000000000000000000000000000000000000000000000000005f5e100"),
				Summary: CallSummary{Kind: "erc20", Asset: "USDC", Recipient: tradeRouter, Amount: "100000000", Token: tradeUSDC, Decimals: 6}}
		},
	}
	for name, mutate := range cases {
		r := sellRequest(t)
		mutate(&r)
		if _, _, err := validateSendBatchRequest(r); !errors.Is(err, ErrInvalidBatchRequest) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
