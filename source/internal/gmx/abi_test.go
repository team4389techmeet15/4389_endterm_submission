package gmx

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

// The production encoder is hand-written; this test checks it against go-ethereum's ABI
// packer, which stays in tests only.
func referenceOrder(t *testing.T, o Order, collateral *big.Int) []byte {
	t.Helper()
	mustType := func(name string, c []abi.ArgumentMarshaling) abi.Type {
		v, err := abi.NewType(name, "", c)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	components := []abi.ArgumentMarshaling{
		{Name: "addresses", Type: "tuple", Components: []abi.ArgumentMarshaling{{Name: "receiver", Type: "address"}, {Name: "cancellationReceiver", Type: "address"}, {Name: "callbackContract", Type: "address"}, {Name: "uiFeeReceiver", Type: "address"}, {Name: "market", Type: "address"}, {Name: "initialCollateralToken", Type: "address"}, {Name: "swapPath", Type: "address[]"}}},
		{Name: "numbers", Type: "tuple", Components: []abi.ArgumentMarshaling{{Name: "sizeDeltaUsd", Type: "uint256"}, {Name: "initialCollateralDeltaAmount", Type: "uint256"}, {Name: "triggerPrice", Type: "uint256"}, {Name: "acceptablePrice", Type: "uint256"}, {Name: "executionFee", Type: "uint256"}, {Name: "callbackGasLimit", Type: "uint256"}, {Name: "minOutputAmount", Type: "uint256"}, {Name: "validFromTime", Type: "uint256"}}},
		{Name: "orderType", Type: "uint8"}, {Name: "decreasePositionSwapType", Type: "uint8"}, {Name: "isLong", Type: "bool"}, {Name: "shouldUnwrapNativeToken", Type: "bool"}, {Name: "autoCancel", Type: "bool"}, {Name: "referralCode", Type: "bytes32"}, {Name: "dataList", Type: "bytes32[]"},
	}
	type addresses struct {
		Receiver, CancellationReceiver, CallbackContract, UiFeeReceiver, Market, InitialCollateralToken common.Address
		SwapPath                                                                                        []common.Address
	}
	type numbers struct{ SizeDeltaUsd, InitialCollateralDeltaAmount, TriggerPrice, AcceptablePrice, ExecutionFee, CallbackGasLimit, MinOutputAmount, ValidFromTime *big.Int }
	type params struct {
		Addresses                                   addresses
		Numbers                                     numbers
		OrderType, DecreasePositionSwapType         uint8
		IsLong, ShouldUnwrapNativeToken, AutoCancel bool
		ReferralCode                                [32]byte
		DataList                                    [][32]byte
	}
	trigger := o.TriggerPrice
	if trigger == nil {
		trigger = new(big.Int)
	}
	owner := common.Address(o.Owner)
	p := params{
		Addresses: addresses{Receiver: owner, CancellationReceiver: owner, Market: common.Address(o.Market), InitialCollateralToken: common.Address(WETH), SwapPath: []common.Address{}},
		Numbers:   numbers{o.SizeDeltaUSD, collateral, trigger, o.AcceptablePrice, o.ExecutionFee, new(big.Int), new(big.Int), new(big.Int)},
		OrderType: uint8(o.Kind), IsLong: o.IsLong, ShouldUnwrapNativeToken: o.Kind != MarketIncrease, DataList: [][32]byte{},
	}
	create, err := abi.Arguments{{Type: mustType("tuple", components)}}.Pack(p)
	if err != nil {
		t.Fatal(err)
	}
	create = append([]byte{0xf5, 0x9c, 0x48, 0xeb}, create...)
	total := new(big.Int).Add(o.ExecutionFee, collateral)
	send, _ := abi.Arguments{{Type: mustType("address", nil)}, {Type: mustType("uint256", nil)}}.Pack(common.Address(OrderVault), total)
	send = append([]byte{0x7d, 0x39, 0xaa, 0xf1}, send...)
	data, _ := abi.Arguments{{Type: mustType("bytes[]", nil)}}.Pack([][]byte{send, create})
	return append([]byte{0xac, 0x96, 0x50, 0xd8}, data...)
}

func TestHandEncodedOrderMatchesTheABIPacker(t *testing.T) {
	owner := mustAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	usd := new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)
	for _, o := range []Order{
		{Owner: owner, Market: ETHMarket, Kind: MarketIncrease, IsLong: true, CollateralWei: big.NewInt(5e15),
			SizeDeltaUSD: new(big.Int).Mul(usd, big.NewInt(20)), TriggerPrice: new(big.Int), AcceptablePrice: new(big.Int).Mul(usd, big.NewInt(4000)), ExecutionFee: big.NewInt(1e15)},
		{Owner: owner, Market: BTCMarket, Kind: StopLossDecrease, IsLong: false, CollateralWei: new(big.Int),
			SizeDeltaUSD: new(big.Int).Mul(usd, big.NewInt(7)), TriggerPrice: new(big.Int).Mul(usd, big.NewInt(90000)), AcceptablePrice: new(big.Int).Mul(usd, big.NewInt(91000)), ExecutionFee: big.NewInt(2e15)},
	} {
		call, err := BuildOrder(o)
		if err != nil {
			t.Fatal(err)
		}
		collateral := new(big.Int)
		if o.Kind == MarketIncrease {
			collateral = o.CollateralWei
		}
		if want := referenceOrder(t, o, collateral); !bytes.Equal(call.Data, want) {
			t.Fatalf("kind %d: hand encoding differs from the ABI packer\n got %x\nwant %x", o.Kind, call.Data, want)
		}
	}
}
