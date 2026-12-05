package walletbridge

import (
	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"testing"
)

func TestGMXOrderNarrowArbitrumSigning(t *testing.T) {
	owner := core.Address{19: 1}
	req := gmxRequestForOwner(t, owner)
	if _, _, e := validateSignTxRequest(req); e != nil {
		t.Fatal(e)
	}
	req.ChainID = core.Sepolia
	if _, _, e := validateSignTxRequest(req); e == nil {
		t.Fatal("Sepolia GMX accepted")
	}
	req.ChainID = gmx.ChainID
	req.To = owner.Checksum()
	if _, _, e := validateSignTxRequest(req); e == nil {
		t.Fatal("arbitrary Arbitrum target accepted")
	}
}

func TestGMXPlaywrightFixtureExactPayload(t *testing.T) {
	owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	req := gmxRequestForOwner(t, owner)
	summary, _ := json.Marshal(req.Summary)
	t.Logf("chain=%d to=%s value=%s calldata=0x%s summary=%s", req.ChainID, req.To, req.ValueWei.String(), hex.EncodeToString(req.Data), summary)
}

func TestGMXRealOrderFixtureExactPayload(t *testing.T) {
	owner, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	req := gmxRealRequestForOwner(t, owner)
	summary, _ := json.Marshal(req.Summary)
	t.Logf("chain=%d to=%s value=%s calldata=0x%s summary=%s", req.ChainID, req.To, req.ValueWei.String(), hex.EncodeToString(req.Data), summary)
}

func gmxRequestForOwner(t *testing.T, owner core.Address) SignTxRequest {
	t.Helper()
	call, e := gmx.BuildOrder(gmx.Order{Owner: owner, Market: gmx.ETHMarket, Kind: gmx.MarketIncrease, IsLong: true, CollateralWei: big.NewInt(5e15), SizeDeltaUSD: big.NewInt(10e15), TriggerPrice: new(big.Int), AcceptablePrice: big.NewInt(1e9), ExecutionFee: big.NewInt(5e14)})
	if e != nil {
		t.Fatal(e)
	}
	v, _ := core.UnitsFromBigInt(call.Value)
	return SignTxRequest{From: owner.Checksum(), To: call.To.Checksum(), ChainID: gmx.ChainID, ValueWei: v, Data: call.Data, MaxFeePerGas: big.NewInt(24_026_400), Summary: CallSummary{Kind: "gmx_order", Asset: "ETH", Recipient: owner.Checksum(), Amount: "5000000000000000", Decimals: 18, Market: gmx.ETHMarket.Checksum(), Side: "long", OrderType: 2, SizeUSD: "10000000000000000", Trigger: "0", Acceptable: "1000000000", ExecutionFee: "500000000000000"}}
}

// gmxRealRequestForOwner reproduces the most recent real 0.005 ETH, 2x order
// that reached the signing page. The price-derived size, acceptable price, and
// execution fee were read from Arbitrum Sepolia by the app.
func gmxRealRequestForOwner(t *testing.T, owner core.Address) SignTxRequest {
	t.Helper()
	size, _ := new(big.Int).SetString("16691112541800000000000000000000", 10)
	acceptable, _ := new(big.Int).SetString("1685802366721800", 10)
	fee, _ := new(big.Int).SetString("435510555480000", 10)
	collateral := big.NewInt(5_000_000_000_000_000)
	call, e := gmx.BuildOrder(gmx.Order{Owner: owner, Market: gmx.ETHMarket, Kind: gmx.MarketIncrease, IsLong: true, CollateralWei: collateral, SizeDeltaUSD: size, TriggerPrice: new(big.Int), AcceptablePrice: acceptable, ExecutionFee: fee})
	if e != nil {
		t.Fatal(e)
	}
	v, _ := core.UnitsFromBigInt(call.Value)
	return SignTxRequest{From: owner.Checksum(), To: call.To.Checksum(), ChainID: gmx.ChainID, ValueWei: v, Data: call.Data, MaxFeePerGas: big.NewInt(24_026_400), Summary: CallSummary{Kind: "gmx_order", Asset: "ETH", Recipient: owner.Checksum(), Amount: collateral.String(), Decimals: 18, Market: gmx.ETHMarket.Checksum(), Side: "long", OrderType: 2, SizeUSD: size.String(), Trigger: "0", Acceptable: acceptable.String(), ExecutionFee: fee.String()}}
}
