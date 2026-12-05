package walletbridge

import (
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/lending"
)

func lendingRequest(t *testing.T, symbol, action string) SignTxRequest {
	t.Helper()
	owner, _ := core.ParseAddress(tradeUser)
	m, err := lending.Reserve(core.Sepolia, symbol)
	if err != nil {
		t.Fatal(err)
	}
	amount := core.UnitsFromUint64(1000000)
	to, data, err := lending.Build(m, action, owner, amount)
	if err != nil {
		t.Fatal(err)
	}
	return SignTxRequest{ChainID: core.Sepolia, From: tradeUser, To: to.Checksum(), Data: data, Summary: CallSummary{
		Kind: "lend_" + action, Recipient: tradeUser, Amount: amount.String(), Decimals: m.Decimals,
		Asset: m.Symbol, Token: m.Underlying.Checksum(), Spender: m.Pool.Checksum(),
	}}
}

// The bridge decodes lending calls with internal/chain/decode, independently of
// internal/lending, which builds them.
func TestLendingReviewedCall(t *testing.T) {
	other, _ := lending.Reserve(core.Sepolia, "LINK")
	for _, symbol := range []string{"USDC", "WETH", "LINK"} {
		for _, action := range []string{"approve", "supply", "withdraw"} {
			req := lendingRequest(t, symbol, action)
			if _, s, err := validateSignTxRequest(req); err != nil || s.Summary.Asset != symbol {
				t.Fatalf("%s %s: %v", symbol, action, err)
			}
			changes := map[string]func(*SignTxRequest){
				"anvil":                func(r *SignTxRequest) { r.ChainID = core.Anvil },
				"target is signer":     func(r *SignTxRequest) { r.To = r.From },
				"address byte":         func(r *SignTxRequest) { r.Data[35] ^= 1 },
				"amount byte":          func(r *SignTxRequest) { r.Data[67] ^= 1 },
				"trailing byte":        func(r *SignTxRequest) { r.Data = append(r.Data, 0) },
				"ETH value":            func(r *SignTxRequest) { r.ValueWei = core.UnitsFromUint64(1) },
				"summary amount":       func(r *SignTxRequest) { r.Summary.Amount = "1000001" },
				"summary kind":         func(r *SignTxRequest) { r.Summary.Kind = "lend_borrow" },
				"recipient not signer": func(r *SignTxRequest) { r.Summary.Recipient = tradeRouter },
			}
			if symbol != "LINK" {
				changes["another reserve's token"] = func(r *SignTxRequest) { r.Summary.Token = other.Underlying.Checksum() }
			}
			for name, change := range changes {
				r := lendingRequest(t, symbol, action)
				change(&r)
				if _, _, err := validateSignTxRequest(r); err == nil {
					t.Errorf("%s %s accepted with %s", symbol, action, name)
				}
			}
		}
	}
	// A beneficiary other than the signer is refused.
	r := lendingRequest(t, "WETH", "supply")
	r.Data[4+2*32+31] ^= 1
	if _, _, err := validateSignTxRequest(r); err == nil {
		t.Error("supply on behalf of someone else accepted")
	}
	// A nonzero referral code is not canonical.
	r = lendingRequest(t, "WETH", "supply")
	r.Data[len(r.Data)-1] = 1
	if _, _, err := validateSignTxRequest(r); err == nil {
		t.Error("supply with a referral code accepted")
	}
}
