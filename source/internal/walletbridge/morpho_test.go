package walletbridge

import (
	"encoding/hex"
	"math/big"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
)

func morphoSummaryFor(kind, asset string, decimals uint8, data []byte, owner core.Address, amount string) CallSummary {
	return CallSummary{Kind: kind, Asset: asset, Amount: amount, Decimals: decimals, Recipient: owner.Checksum(), LPData: "0x" + hex.EncodeToString(data)}
}

func morphoSummary(kind string, data []byte, owner core.Address, amount string) CallSummary {
	return morphoSummaryFor(kind, "USDC", 6, data, owner, amount)
}

func morphoSignFor(to core.Address, owner core.Address, kind, asset string, decimals uint8, data []byte, amount string) SignTxRequest {
	return SignTxRequest{ChainID: core.Sepolia, From: owner.Checksum(), To: to.Checksum(), Data: data, Summary: morphoSummaryFor(kind, asset, decimals, data, owner, amount)}
}

func morphoSign(to core.Address, owner core.Address, kind string, data []byte, amount string) SignTxRequest {
	return morphoSignFor(to, owner, kind, "USDC", 6, data, amount)
}

// Every Morpho call the app builds passes the bridge's validation for its signer.
func TestMorphoCallsPassValidation(t *testing.T) {
	owner := core.Address{19: 0x42}
	m, _ := morpho.MarketByKey("weth-usdc")
	v, _ := morpho.VaultByKey("optimex-usdc")
	amt, zero := big.NewInt(5_000_000), new(big.Int)
	build := func(b []byte, err error) []byte {
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for kind, c := range map[string]struct {
		to       core.Address
		asset    string
		decimals uint8
		data     []byte
	}{
		"morpho_vault_deposit":       {v.Address, "USDC", 6, build(morpho.VaultDeposit(amt, owner))},
		"morpho_vault_withdraw":      {v.Address, "USDC", 6, build(morpho.VaultWithdraw(amt, owner, owner))},
		"morpho_vault_redeem":        {v.Address, "USDC", 6, build(morpho.VaultRedeem(amt, owner, owner))},
		"morpho_supply":              {morpho.Blue, "USDC", 6, build(morpho.Supply(m.Params, amt, owner))},
		"morpho_withdraw":            {morpho.Blue, "USDC", 6, build(morpho.Withdraw(m.Params, zero, amt, owner, owner))},
		"morpho_collateral_supply":   {morpho.Blue, "WETH", 18, build(morpho.SupplyCollateral(m.Params, amt, owner))},
		"morpho_collateral_withdraw": {morpho.Blue, "WETH", 18, build(morpho.WithdrawCollateral(m.Params, amt, owner, owner))},
		"morpho_borrow":              {morpho.Blue, "USDC", 6, build(morpho.Borrow(m.Params, amt, owner, owner))},
		"morpho_repay":               {morpho.Blue, "USDC", 6, build(morpho.Repay(m.Params, zero, amt, owner))},
	} {
		if _, _, err := validateSignTxRequest(morphoSignFor(c.to, owner, kind, c.asset, c.decimals, c.data, amt.String())); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

// Tampering is refused: another receiver, an unpinned market, a summary that does not
// carry the exact calldata, ETH value, or an approval to a spender outside the pinned set.
func TestMorphoValidationRefusesTampering(t *testing.T) {
	owner := core.Address{19: 0x42}
	other := core.Address{19: 0x99}
	m, _ := morpho.MarketByKey("weth-usdc")
	amt := big.NewInt(5_000_000)
	borrow, _ := morpho.Borrow(m.Params, amt, owner, other) // receiver is someone else
	foreign := m.Params
	foreign.Oracle = core.Address{19: 0x77}
	unpinned, _ := morpho.Supply(foreign, amt, owner)
	supply, _ := morpho.Supply(m.Params, amt, owner)
	badApprove, _ := morpho.Approve(other, amt)
	cases := map[string]SignTxRequest{
		"borrow to another receiver": morphoSign(morpho.Blue, owner, "morpho_borrow", borrow, amt.String()),
		"unpinned market":            morphoSign(morpho.Blue, owner, "morpho_supply", unpinned, amt.String()),
		"wrong target":               morphoSign(morpho.WETH9, owner, "morpho_supply", supply, amt.String()),
		"approval to an outsider":    morphoSign(morpho.USDC, owner, "morpho_approve", badApprove, amt.String()),
	}
	mismatch := morphoSign(morpho.Blue, owner, "morpho_supply", supply, amt.String())
	mismatch.Summary.LPData = "0x00"
	cases["summary does not carry the calldata"] = mismatch
	withValue := morphoSign(morpho.Blue, owner, "morpho_supply", supply, amt.String())
	withValue.ValueWei = core.UnitsFromUint64(1)
	cases["ETH value"] = withValue
	wrongKind := morphoSign(morpho.Blue, owner, "morpho_borrow", supply, amt.String())
	cases["kind does not match the call"] = wrongKind
	// VHA-014: summary amount, asset, and decimals are bound to decoded calldata.
	wrongAmt := morphoSign(morpho.Blue, owner, "morpho_supply", supply, "1")
	cases["summary amount mismatch"] = wrongAmt
	wrongAsset := morphoSignFor(morpho.Blue, owner, "morpho_supply", "WETH", 6, supply, amt.String())
	cases["summary asset mismatch"] = wrongAsset
	wrongDec := morphoSignFor(morpho.Blue, owner, "morpho_supply", "USDC", 18, supply, amt.String())
	cases["summary decimals mismatch"] = wrongDec
	collSupply, _ := morpho.SupplyCollateral(m.Params, amt, owner)
	cases["collateral supply claimed as USDC"] = morphoSign(morpho.Blue, owner, "morpho_collateral_supply", collSupply, amt.String())
	for name, req := range cases {
		if _, _, err := validateSignTxRequest(req); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// A batch is a wrap, exact approvals to the action's own target, one action, and after a
// repay an approval reset to zero. Anything else is refused.
func TestMorphoBatchShape(t *testing.T) {
	owner := core.Address{19: 0x42}
	m, _ := morpho.MarketByKey("weth-usdc")
	v, _ := morpho.VaultByKey("optimex-usdc")
	amt, zero := big.NewInt(5_000_000), new(big.Int)
	approveTo := func(spender core.Address, n *big.Int) BatchCallSpec {
		d, _ := morpho.Approve(spender, n)
		return BatchCallSpec{To: morpho.USDC.Checksum(), Data: d, Summary: CallSummary{Kind: "morpho_approve", Asset: "USDC", Amount: n.String(), Decimals: 6, LPData: "0x" + hex.EncodeToString(d)}}
	}
	action := func(to core.Address, kind string, d []byte) BatchCallSpec {
		return BatchCallSpec{To: to.Checksum(), Data: d, Summary: morphoSummary(kind, d, owner, amt.String())}
	}
	deposit, _ := morpho.VaultDeposit(amt, owner)
	repay, _ := morpho.Repay(m.Params, zero, amt, owner)
	supply, _ := morpho.Supply(m.Params, amt, owner)
	batch := func(calls ...BatchCallSpec) SendBatchRequest {
		return SendBatchRequest{From: owner.Checksum(), ChainID: core.Sepolia, Calls: calls}
	}
	good := map[string]SendBatchRequest{
		"approve then deposit":  batch(approveTo(v.Address, amt), action(v.Address, "morpho_vault_deposit", deposit)),
		"approve, repay, reset": batch(approveTo(morpho.Blue, amt), action(morpho.Blue, "morpho_repay", repay), approveTo(morpho.Blue, zero)),
		"approve then supply":   batch(approveTo(morpho.Blue, amt), action(morpho.Blue, "morpho_supply", supply)),
	}
	for name, req := range good {
		if _, _, err := validateSendBatchRequest(req); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := map[string]SendBatchRequest{
		"approval to another target": batch(approveTo(morpho.Blue, amt), action(v.Address, "morpho_vault_deposit", deposit)),
		"two actions":                batch(approveTo(morpho.Blue, amt), action(morpho.Blue, "morpho_supply", supply), action(morpho.Blue, "morpho_supply", supply)),
		"reset after a supply":       batch(approveTo(morpho.Blue, amt), action(morpho.Blue, "morpho_supply", supply), approveTo(morpho.Blue, zero)),
		"positive approval after":    batch(action(morpho.Blue, "morpho_repay", repay), approveTo(morpho.Blue, amt)),
		"approvals only":             batch(approveTo(morpho.Blue, amt), approveTo(morpho.Blue, amt)),
	}
	for name, req := range bad {
		if _, _, err := validateSendBatchRequest(req); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
