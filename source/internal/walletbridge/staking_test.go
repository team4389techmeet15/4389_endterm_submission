package walletbridge

import (
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/staking"
)

func stakingRequest(t *testing.T, action string) SignTxRequest {
	t.Helper()
	owner, _ := core.ParseAddress(tradeUser)
	l, _ := staking.Sepolia(core.Sepolia)
	amount := core.UnitsFromUint64(10_000_000_000_000_000)
	c, err := staking.Build(core.Sepolia, action, owner, amount)
	if err != nil {
		t.Fatal(err)
	}
	value, _ := core.UnitsFromBigInt(c.Value)
	asset := map[string]string{"submit": "ETH", "approve": "stETH", "wrap": "stETH", "unwrap": "wstETH"}[action]
	return SignTxRequest{ChainID: core.Sepolia, From: tradeUser, To: c.To.Checksum(), ValueWei: value, Data: c.Data, Summary: CallSummary{
		Kind: "stake_" + action, Asset: asset, Amount: amount.String(), Decimals: 18, Recipient: tradeUser,
		Token: l.StETH.Checksum(), Spender: l.WstETH.Checksum(),
	}}
}

// The bridge decodes staking calls with internal/chain/decode, independently of
// internal/staking, which builds them.
func TestStakingReviewedCall(t *testing.T) {
	l, _ := staking.Sepolia(core.Sepolia)
	for _, action := range []string{"submit", "approve", "wrap", "unwrap"} {
		if _, s, err := validateSignTxRequest(stakingRequest(t, action)); err != nil || s.Summary.Kind != "stake_"+action {
			t.Fatalf("%s: %v", action, err)
		}
		changes := map[string]func(*SignTxRequest){
			"anvil":            func(r *SignTxRequest) { r.ChainID = core.Anvil },
			"recipient":        func(r *SignTxRequest) { r.Summary.Recipient = tradeRouter },
			"summary amount":   func(r *SignTxRequest) { r.Summary.Amount = "1" },
			"summary kind":     func(r *SignTxRequest) { r.Summary.Kind = "stake_withdraw" },
			"wrong asset":      func(r *SignTxRequest) { r.Summary.Asset = "USDC" },
			"trailing byte":    func(r *SignTxRequest) { r.Data = append(r.Data, 0) },
			"swapped contract": func(r *SignTxRequest) { r.Summary.Token, r.Summary.Spender = r.Summary.Spender, r.Summary.Token },
			"decimals":         func(r *SignTxRequest) { r.Summary.Decimals = 6 },
		}
		if action == "submit" {
			changes["value"] = func(r *SignTxRequest) { r.ValueWei = core.UnitsFromUint64(1) }
			changes["referral"] = func(r *SignTxRequest) { r.Data[35] = 1 }
		} else {
			changes["eth value"] = func(r *SignTxRequest) { r.ValueWei = core.UnitsFromUint64(1) }
			changes["amount byte"] = func(r *SignTxRequest) { r.Data[len(r.Data)-1] ^= 1 }
		}
		if action == "approve" {
			changes["spender"] = func(r *SignTxRequest) { r.Data[35] ^= 1 }
		}
		if action == "wrap" || action == "unwrap" {
			changes["target stETH"] = func(r *SignTxRequest) { r.To = l.StETH.Checksum() }
		} else {
			changes["target wstETH"] = func(r *SignTxRequest) { r.To = l.WstETH.Checksum() }
		}
		for name, change := range changes {
			r := stakingRequest(t, action)
			change(&r)
			if _, _, err := validateSignTxRequest(r); err == nil {
				t.Errorf("%s accepted with %s", action, name)
			}
		}
	}
}

// A wrap that is not yet approved goes to the wallet as one batch: the exact approval,
// then the wrap. No other shape of Lido batch is accepted.
func TestStakingBatchIsApproveThenWrap(t *testing.T) {
	call := func(action, amount string) BatchCallSpec {
		r := stakingRequest(t, action)
		if amount != "" {
			r.Summary.Amount = amount
		}
		return BatchCallSpec{To: r.To, ValueWei: r.ValueWei, Data: r.Data, Summary: r.Summary}
	}
	batch := func(calls ...BatchCallSpec) error {
		_, _, err := validateSendBatchRequest(SendBatchRequest{From: tradeUser, ChainID: core.Sepolia, Calls: calls})
		return err
	}
	if err := batch(call("approve", ""), call("wrap", "")); err != nil {
		t.Fatalf("approve then wrap: %v", err)
	}
	if _, _, err := validateSendBatchRequest(SendBatchRequest{From: tradeUser, ChainID: core.Anvil, Calls: []BatchCallSpec{call("approve", ""), call("wrap", "")}}); err == nil {
		t.Error("a Lido batch on Anvil was accepted")
	}
	wrapOther := call("wrap", "")
	wrapOther.Summary.Amount, wrapOther.Data = "20000000000000000", append(wrapOther.Data[:4:4], stakingRequest(t, "wrap").Data[4:]...)
	for name, calls := range map[string][]BatchCallSpec{
		"wrap then approve":   {call("wrap", ""), call("approve", "")},
		"stake then wrap":     {call("submit", ""), call("wrap", "")},
		"two approvals":       {call("approve", ""), call("approve", "")},
		"unwrap then wrap":    {call("unwrap", ""), call("wrap", "")},
		"other amount":        {call("approve", ""), wrapOther},
		"approve, wrap, wrap": {call("approve", ""), call("wrap", ""), call("wrap", "")},
	} {
		if err := batch(calls...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
