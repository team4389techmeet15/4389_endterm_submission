//go:build playwright

package walletbridge

import (
	"math/big"
	"testing"

	"accesslayer/internal/cctp"
	"accesslayer/internal/core"
	"accesslayer/internal/flash"
	"accesslayer/internal/xchain"
)

// Reviewed request fixtures for the flash and cross-chain page decoders.

func flashDeployRequest(t *testing.T) SignTxRequest {
	t.Helper()
	owner, _ := core.ParseAddress(tradeUser)
	receiver, err := flash.Create2Address(owner, flash.CreationCode())
	if err != nil {
		t.Fatal(err)
	}
	call, _, err := flash.BuildDeploy(core.Sepolia, owner, flash.CreationCode())
	if err != nil {
		t.Fatal(err)
	}
	return SignTxRequest{From: owner.Checksum(), To: call.To.Checksum(), ChainID: core.Sepolia, Data: call.Data,
		Summary: CallSummary{Kind: "flash_deploy", Asset: "FLASH", Amount: "0", Recipient: owner.Checksum(), Receiver: receiver.Checksum()}}
}

func flashArbRequest(t *testing.T) SignTxRequest {
	t.Helper()
	owner, _ := core.ParseAddress(tradeUser)
	d, _ := flash.Sepolia(core.Sepolia)
	receiver, err := flash.Create2Address(owner, flash.CreationCode())
	if err != nil {
		t.Fatal(err)
	}
	p := flash.Plan{Source: flash.Uniswap, LoanFee: 3000, BorrowToken: d.USDC, Amount: big.NewInt(2_000_000_000), BuyFee: 500, SellFee: 100, MinMid: big.NewInt(1), MinProfit: big.NewInt(1), Deadline: 200}
	call, err := flash.BuildRun(core.Sepolia, receiver, p, 100)
	if err != nil {
		t.Fatal(err)
	}
	return SignTxRequest{From: owner.Checksum(), To: receiver.Checksum(), ChainID: core.Sepolia, Data: call.Data,
		Summary: CallSummary{Kind: "flash_arb", Asset: "USDC", Token: d.USDC.Checksum(), Amount: p.Amount.String(), Decimals: 6,
			Recipient: owner.Checksum(), Receiver: receiver.Checksum(), Source: "uniswap", LoanFee: 3000, BuyFee: 500, SellFee: 100, MinProfit: "1"}}
}

func bridgeRequest(t *testing.T, dest string) SignTxRequest {
	t.Helper()
	owner, _ := core.ParseAddress(tradeUser)
	amount := big.NewInt(10_000_000_000_000_000) // 0.01 ETH
	var call xchain.Call
	var err error
	switch dest {
	case "OP Sepolia":
		call, err = xchain.BuildDeposit(core.Sepolia, xchain.OPSepolia, owner, amount)
	case "Arbitrum Sepolia":
		call, err = xchain.BuildArbitrumDeposit(core.Sepolia, owner, amount, xchain.RetryableFees{
			MaxSubmissionCost: big.NewInt(18_200), MaxFeePerGas: big.NewInt(100_000_000), GasLimit: 100000,
		})
	default:
		dest = "Base Sepolia"
		call, err = xchain.BuildDeposit(core.Sepolia, xchain.BaseSepolia, owner, amount)
	}
	if err != nil {
		t.Fatal(err)
	}
	units, err := core.UnitsFromBigInt(call.Value)
	if err != nil {
		t.Fatal(err)
	}
	return SignTxRequest{From: owner.Checksum(), To: call.To.Checksum(), ChainID: core.Sepolia, ValueWei: units, Data: call.Data,
		Summary: CallSummary{Kind: "bridge_deposit", Asset: "ETH", Amount: amount.String(), Decimals: 18, Recipient: owner.Checksum(), Destination: dest}}
}

func cctpApproveRequest(t *testing.T) SignTxRequest {
	t.Helper()
	owner, _ := core.ParseAddress(tradeUser)
	amount := big.NewInt(1_000_000) // 1 USDC
	call, err := cctp.BuildApprove(core.Sepolia, amount)
	if err != nil {
		t.Fatal(err)
	}
	return SignTxRequest{From: owner.Checksum(), To: call.To.Checksum(), ChainID: core.Sepolia, Data: call.Data,
		Summary: CallSummary{Kind: "cctp_approve", Asset: "USDC", Token: cctp.USDC.Checksum(), Spender: cctp.Messenger.Checksum(), Amount: amount.String(), Decimals: 6, Recipient: owner.Checksum()}}
}

func cctpBurnRequest(t *testing.T) SignTxRequest {
	t.Helper()
	owner, _ := core.ParseAddress(tradeUser)
	amount := big.NewInt(1_000_000) // 1 USDC
	b := cctp.Burn{Amount: amount, DestinationDomain: cctp.BaseDomain, Owner: owner, MaxFee: big.NewInt(50_000), Finality: cctp.FastFinality}
	call, err := cctp.BuildBurn(core.Sepolia, b)
	if err != nil {
		t.Fatal(err)
	}
	return SignTxRequest{From: owner.Checksum(), To: call.To.Checksum(), ChainID: core.Sepolia, Data: call.Data,
		Summary: CallSummary{Kind: "cctp_burn", Asset: "USDC", Token: cctp.USDC.Checksum(), Amount: amount.String(), Decimals: 6,
			Recipient: owner.Checksum(), Destination: "Base Sepolia", Domain: cctp.BaseDomain, MaxFee: b.MaxFee.String(), Finality: uint32(cctp.FastFinality)}}
}

func TestCCTPBatchIsApproveThenBurn(t *testing.T) {
	spec := func(r SignTxRequest) BatchCallSpec {
		return BatchCallSpec{To: r.To, ValueWei: r.ValueWei, Data: r.Data, Summary: r.Summary}
	}
	approve, burn := spec(cctpApproveRequest(t)), spec(cctpBurnRequest(t))
	batch := func(chain core.ChainID, calls ...BatchCallSpec) error {
		_, _, err := validateSendBatchRequest(SendBatchRequest{From: tradeUser, ChainID: chain, Calls: calls})
		return err
	}
	if err := batch(core.Sepolia, approve, burn); err != nil {
		t.Fatalf("approve then burn: %v", err)
	}
	other := cctpApproveRequest(t)
	call, _ := cctp.BuildApprove(core.Sepolia, big.NewInt(100_000_000))
	other.Data, other.Summary.Amount = call.Data, "100000000"
	for name, calls := range map[string][]BatchCallSpec{
		"burn then approve":   {burn, approve},
		"two approvals":       {approve, approve},
		"other amount":        {spec(other), burn},
		"approve, burn, burn": {approve, burn, burn},
	} {
		if err := batch(core.Sepolia, calls...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := batch(core.Anvil, approve, burn); err == nil {
		t.Error("a Circle batch on Anvil was accepted")
	}
}
