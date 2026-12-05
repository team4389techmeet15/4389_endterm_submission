package sim

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/core"
)

// A chat swap's review lists the router call (or the approve and sale of a token sale)
// and the sender's ETH and token balances. A payload that is not that swap is refused.
func TestDescribeSwap(t *testing.T) {
	from, router, weth, token := core.Address{0x01}, core.Address{0x02}, core.Address{0x03}, core.Address{0x04}
	effects := Effects{
		SenderBefore: AccountState{Address: from, ETH: big.NewInt(10_000), Tokens: map[core.Address]*big.Int{token: big.NewInt(50)}},
		SenderAfter:  AccountState{Address: from, ETH: big.NewInt(8_000), Tokens: map[core.Address]*big.Int{token: big.NewInt(70)}},
	}

	// Buy: one router call that pays ETH.
	buy := chain.Payment{ChainID: core.Sepolia, From: from, To: router, Asset: "ETH", Decimals: 18, Amount: core.UnitsFromUint64(1_000)}
	data, err := build.V2SwapCall(core.UnitsFromUint64(19), weth, token, from, 1_900_000_000)
	if err != nil {
		t.Fatal(err)
	}
	payload := chain.Payload{ChainID: core.Sepolia, From: from, To: router, Value: buy.Amount, Data: data}
	d, err := DescribeSwap(payload, buy, Swap{Token: token}, "USDC", 6, effects, FeeQuote{})
	if err != nil || len(d.Calls) != 1 || d.Calls[0].Kind != "uniswap_v2_eth_for_tokens" || d.Calls[0].Recipient != from ||
		len(d.BalanceDeltas) != 2 || d.BalanceDeltas[0].Delta != "-2000" || d.BalanceDeltas[1].Asset != "USDC" || d.BalanceDeltas[1].Delta != "20" {
		t.Fatalf("buy details = %+v, %v", d, err)
	}
	wrong := payload
	wrong.To = core.Address{0x09}
	if _, err := DescribeSwap(wrong, buy, Swap{Token: token}, "USDC", 6, effects, FeeQuote{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("a call to another contract: %v", err)
	}

	// Sale: approve exactly the amount, then the router call, as one batch.
	sell := chain.Payment{ChainID: core.Sepolia, From: from, To: router, Token: token, Asset: "USDC", Decimals: 6, Amount: core.UnitsFromUint64(20)}
	sale, err := build.V2SellCall(sell.Amount, core.UnitsFromUint64(900), token, weth, from, 1_900_000_000)
	if err != nil {
		t.Fatal(err)
	}
	batch := func(amount uint64) chain.Payload {
		t.Helper()
		a, err := build.ApproveCall(router, core.UnitsFromUint64(amount))
		if err != nil {
			t.Fatal(err)
		}
		p, err := build.Batch(core.Sepolia, from, []chain.Payload{
			{ChainID: core.Sepolia, From: from, To: token, Data: a},
			{ChainID: core.Sepolia, From: from, To: router, Data: sale},
		})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	d, err = DescribeSwap(batch(20), sell, Swap{Token: token, Sell: true}, "USDC", 6, effects, FeeQuote{})
	if err != nil || len(d.Calls) != 3 || d.Calls[0].Kind != "atomic_batch" || d.Calls[1].Kind != "erc20_approve" ||
		d.Calls[1].Recipient != router || d.Calls[2].Kind != "uniswap_v2_tokens_for_eth" {
		t.Fatalf("sale details = %+v, %v", d, err)
	}
	if _, err := DescribeSwap(batch(21), sell, Swap{Token: token, Sell: true}, "USDC", 6, effects, FeeQuote{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("an approval of more than the sale: %v", err)
	}

	// VHA-013: DescribeSwap independently decodes V2 buy and sell calldata, rejecting
	// altered recipients, zero minOut, wrong paths, trailing bytes, or bad selectors.
	other := core.Address{0x99}
	badBuyRecipient, _ := build.V2SwapCall(core.UnitsFromUint64(19), weth, token, other, 1_900_000_000)
	badBuyPath, _ := build.V2SwapCall(core.UnitsFromUint64(19), weth, other, from, 1_900_000_000)
	badBuyMinOut := append([]byte{}, data...)
	for i := 4; i < 36; i++ {
		badBuyMinOut[i] = 0
	}
	for name, dBad := range map[string][]byte{
		"buy attacker recipient": badBuyRecipient,
		"buy wrong path":         badBuyPath,
		"buy minOut zero":        badBuyMinOut,
		"buy trailing byte":      append(append([]byte{}, data...), 0x00),
		"buy selector only":      data[:4],
	} {
		p := payload
		p.Data = dBad
		if _, err := DescribeSwap(p, buy, Swap{Token: token}, "USDC", 6, effects, FeeQuote{}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}

	badSellRecipient, _ := build.V2SellCall(sell.Amount, core.UnitsFromUint64(900), token, weth, other, 1_900_000_000)
	badSellPath, _ := build.V2SellCall(sell.Amount, core.UnitsFromUint64(900), other, weth, from, 1_900_000_000)
	badSellMinOut := append([]byte{}, sale...)
	for i := 36; i < 68; i++ {
		badSellMinOut[i] = 0
	}
	badSellSelector := append([]byte{}, sale...)
	badSellSelector[0] ^= 0xff
	for name, sBad := range map[string][]byte{
		"sell attacker recipient": badSellRecipient,
		"sell wrong path":         badSellPath,
		"sell minOut zero":        badSellMinOut,
		"sell bad selector":       badSellSelector,
		"sell trailing byte":      append(append([]byte{}, sale...), 0x00),
	} {
		a, _ := build.ApproveCall(router, sell.Amount)
		p, err := build.Batch(core.Sepolia, from, []chain.Payload{
			{ChainID: core.Sepolia, From: from, To: token, Data: a},
			{ChainID: core.Sepolia, From: from, To: router, Data: sBad},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DescribeSwap(p, sell, Swap{Token: token, Sell: true}, "USDC", 6, effects, FeeQuote{}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
}
