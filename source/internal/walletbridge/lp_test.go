package walletbridge

import (
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/lp"
)

func lpCollectFixture(t *testing.T, owner core.Address) SignTxRequest {
	t.Helper()
	id := big.NewInt(1234)
	data, err := lp.Build(owner, registry.V3Pool{}, lp.Action{Kind: "collect", ID: id})
	if err != nil {
		t.Fatal(err)
	}
	return SignTxRequest{From: owner.Checksum(), To: lp.Manager().Checksum(), ChainID: core.Sepolia, Data: data,
		Summary: CallSummary{Kind: "lp_collect", Asset: "LP", Amount: id.String(), Recipient: owner.Checksum(), LPData: "0x" + hex.EncodeToString(data)}}
}

func TestLPDecoderBindsRecipientAndDeadline(t *testing.T) {
	owner := core.Address{19: 1}
	other := core.Address{19: 2}
	req := lpCollectFixture(t, owner)
	if _, _, err := validateSignTxRequest(req); err != nil {
		t.Fatal(err)
	}
	copy(req.Data[48:68], other[:])
	req.Summary.LPData = "0x" + hex.EncodeToString(req.Data)
	if _, _, err := validateSignTxRequest(req); err == nil {
		t.Fatal("accepted a different recipient")
	}
	data, err := lp.Build(owner, registry.V3Pool{}, lp.Action{Kind: "increase", ID: big.NewInt(1), Amount0: big.NewInt(10), Amount1: new(big.Int), Min0: big.NewInt(9), Min1: new(big.Int), Deadline: uint64(time.Now().Add(11 * time.Minute).Unix())})
	if err != nil {
		t.Fatal(err)
	}
	req.Data = data
	req.Summary.Kind = "lp_increase"
	req.Summary.Amount = "1"
	req.Summary.LPData = "0x" + hex.EncodeToString(data)
	if _, _, err := validateSignTxRequest(req); err == nil {
		t.Fatal("accepted deadline over ten minutes")
	}

	// VHA-014: LP summary.Amount must equal the decoded tokenId.
	mismatchID := lpCollectFixture(t, owner)
	mismatchID.Summary.Amount = "9999"
	if _, _, err := validateSignTxRequest(mismatchID); err == nil {
		t.Fatal("accepted lp_collect with mismatched tokenId summary")
	}
	burnData, err := lp.Build(owner, registry.V3Pool{}, lp.Action{Kind: "burn", ID: big.NewInt(42)})
	if err != nil {
		t.Fatal(err)
	}
	burnReq := SignTxRequest{
		From: owner.Checksum(), To: lp.Manager().Checksum(), ChainID: core.Sepolia, Data: burnData,
		Summary: CallSummary{Kind: "lp_burn", Asset: "LP", Amount: "42", Recipient: owner.Checksum(), LPData: "0x" + hex.EncodeToString(burnData)},
	}
	if _, _, err := validateSignTxRequest(burnReq); err != nil {
		t.Fatalf("canonical lp_burn refused: %v", err)
	}
	burnReq.Summary.Amount = "43"
	if _, _, err := validateSignTxRequest(burnReq); err == nil {
		t.Fatal("accepted lp_burn with mismatched tokenId summary")
	}

	// VHA-040: lp_approve rejects unlimited (uint256.max) approvals and accepts 2^128 - 1.
	u256max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	u128max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	mgrWord := make([]byte, 32)
	mgr := lp.Manager()
	copy(mgrWord[12:], mgr[:])
	maxApp := lp.Encode("approve(address,uint256)", mgrWord, u256max.FillBytes(make([]byte, 32)))
	okBoundApp := lp.Encode("approve(address,uint256)", mgrWord, u128max.FillBytes(make([]byte, 32)))
	usdc := mustBridgeAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	if _, _, err := validateSignTxRequest(SignTxRequest{
		From: owner.Checksum(), To: usdc.Checksum(), ChainID: core.Sepolia, Data: maxApp,
		Summary: CallSummary{Kind: "lp_approve", Asset: "USDC", Decimals: 6, Amount: u256max.String(), LPData: "0x" + hex.EncodeToString(maxApp)},
	}); err == nil {
		t.Fatal("accepted uint256.max lp_approve")
	}
	if _, _, err := validateSignTxRequest(SignTxRequest{
		From: owner.Checksum(), To: usdc.Checksum(), ChainID: core.Sepolia, Data: okBoundApp,
		Summary: CallSummary{Kind: "lp_approve", Asset: "USDC", Decimals: 6, Amount: u128max.String(), LPData: "0x" + hex.EncodeToString(okBoundApp)},
	}); err != nil {
		t.Fatalf("2^128 - 1 lp_approve rejected: %v", err)
	}
	// VHA-014: lp_approve binds summary asset and decimals to the approved token contract.
	if _, _, err := validateSignTxRequest(SignTxRequest{
		From: owner.Checksum(), To: usdc.Checksum(), ChainID: core.Sepolia, Data: okBoundApp,
		Summary: CallSummary{Kind: "lp_approve", Asset: "WETH", Decimals: 18, Amount: u128max.String(), LPData: "0x" + hex.EncodeToString(okBoundApp)},
	}); err == nil {
		t.Fatal("accepted USDC lp_approve displaying WETH/18 summary")
	}
}
