package walletbridge

import (
	"math/big"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/flash"
	"accesslayer/internal/xchain"
)

func TestFlashAndBridgeSigningValidation(t *testing.T) {
	owner, _ := core.ParseAddress(tradeUser)
	d, _ := flash.Sepolia(core.Sepolia)
	receiver, _ := flash.Create2Address(owner, flash.CreationCode())
	deploy, _, _ := flash.BuildDeploy(core.Sepolia, owner, flash.CreationCode())
	deployReq := SignTxRequest{From: owner.Checksum(), To: deploy.To.Checksum(), ChainID: core.Sepolia, Data: deploy.Data, Summary: CallSummary{Kind: "flash_deploy", Asset: "FLASH", Amount: "0", Recipient: owner.Checksum(), Receiver: receiver.Checksum()}}
	if _, _, err := validateSignTxRequest(deployReq); err != nil {
		t.Fatal(err)
	}

	p := flash.Plan{Source: flash.Uniswap, LoanFee: 3000, BorrowToken: d.USDC, Amount: big.NewInt(2_000_000_000), BuyFee: 500, SellFee: 100, MinMid: big.NewInt(1), MinProfit: big.NewInt(1), Deadline: 200}
	run, _ := flash.BuildRun(core.Sepolia, receiver, p, 100)
	runReq := SignTxRequest{From: owner.Checksum(), To: receiver.Checksum(), ChainID: core.Sepolia, Data: run.Data, Summary: CallSummary{Kind: "flash_arb", Asset: "USDC", Token: d.USDC.Checksum(), Amount: p.Amount.String(), Decimals: 6, Recipient: owner.Checksum(), Receiver: receiver.Checksum(), Source: "uniswap", LoanFee: 3000, BuyFee: 500, SellFee: 100, MinProfit: "1"}}
	if _, _, err := validateSignTxRequest(runReq); err != nil {
		t.Fatal(err)
	}
	runReq.Summary.MinProfit = "2"
	if _, _, err := validateSignTxRequest(runReq); err == nil {
		t.Fatal("accepted changed profit")
	}

	b, err := xchain.BuildDeposit(core.Sepolia, xchain.BaseSepolia, owner, big.NewInt(10_000_000_000_000_000))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := core.UnitsFromBigInt(b.Value)
	bReq := SignTxRequest{From: owner.Checksum(), To: b.To.Checksum(), ChainID: core.Sepolia, ValueWei: u, Data: b.Data, Summary: CallSummary{Kind: "bridge_deposit", Asset: "ETH", Amount: b.Value.String(), Decimals: 18, Recipient: owner.Checksum(), Destination: "Base Sepolia"}}
	if _, _, err := validateSignTxRequest(bReq); err != nil {
		t.Fatal(err)
	}
	bReq.Summary.Destination = "OP Sepolia"
	if _, _, err := validateSignTxRequest(bReq); err == nil {
		t.Fatal("accepted destination mismatch")
	}

	// VHA-014: Arbitrum bridge_deposit binds summary.Amount to decoded l2CallValue.
	arbAmount := big.NewInt(10_000_000_000_000_000)
	arb, err := xchain.BuildArbitrumDeposit(core.Sepolia, owner, arbAmount, xchain.RetryableFees{
		MaxSubmissionCost: big.NewInt(18_200), MaxFeePerGas: big.NewInt(100_000_000), GasLimit: 100000,
	})
	if err != nil {
		t.Fatal(err)
	}
	arbVal, _ := core.UnitsFromBigInt(arb.Value)
	arbReq := SignTxRequest{
		From: owner.Checksum(), To: arb.To.Checksum(), ChainID: core.Sepolia, ValueWei: arbVal, Data: arb.Data,
		Summary: CallSummary{Kind: "bridge_deposit", Asset: "ETH", Amount: arbAmount.String(), Decimals: 18, Recipient: owner.Checksum(), Destination: "Arbitrum Sepolia"},
	}
	if _, _, err := validateSignTxRequest(arbReq); err != nil {
		t.Fatalf("canonical Arbitrum bridge refused: %v", err)
	}
	arbReq.Summary.Amount = "1"
	if _, _, err := validateSignTxRequest(arbReq); err == nil {
		t.Fatal("accepted Arbitrum bridge with mismatched l2CallValue summary")
	}

	// VHA-040: cctp_approve rejects zero amount and unlimited (uint256.max) amount.
	buildApprove := func(amt *big.Int) SignTxRequest {
		data := make([]byte, 4+64)
		copy(data[:4], []byte{0x09, 0x5e, 0xa7, 0xb3})
		copy(data[4+12:4+32], cctpMessenger[:])
		amt.FillBytes(data[4+32:])
		return SignTxRequest{
			From: owner.Checksum(), To: flashUSDC.Checksum(), ChainID: core.Sepolia, Data: data,
			Summary: CallSummary{Kind: "cctp_approve", Asset: "USDC", Token: flashUSDC.Checksum(), Spender: cctpMessenger.Checksum(), Amount: amt.String(), Decimals: 6, Recipient: owner.Checksum()},
		}
	}
	if _, _, err := validateSignTxRequest(buildApprove(big.NewInt(0))); err == nil {
		t.Fatal("accepted zero-amount cctp_approve")
	}
	u256max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	if _, _, err := validateSignTxRequest(buildApprove(u256max)); err == nil {
		t.Fatal("accepted uint256.max cctp_approve")
	}
}
