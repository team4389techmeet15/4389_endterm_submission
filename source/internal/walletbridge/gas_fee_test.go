package walletbridge

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/core"
)

func TestSignTxFeeSuggestionsValidatedAndSerialized(t *testing.T) {
	request := SignTxRequest{
		From: testAddrValid, To: testRecipientValid, ChainID: core.Sepolia, ValueWei: core.UnitsFromUint64(7),
		Summary:      CallSummary{Kind: "eth", Asset: "ETH", Recipient: testRecipientValid, Amount: "7", Decimals: 18},
		MaxFeePerGas: big.NewInt(3000000000), MaxPriorityFeePerGas: big.NewInt(1000000000),
	}
	_, session, err := validateSignTxRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if session.MaxFeePerGasHex != "0xb2d05e00" || session.MaxPriorityFeePerGasHex != "0x3b9aca00" {
		t.Fatalf("fees lost: %+v", session)
	}
	for _, tc := range []struct{ cap, tip *big.Int }{
		{nil, big.NewInt(1)}, {big.NewInt(0), big.NewInt(0)}, {big.NewInt(3), big.NewInt(4)}, {big.NewInt(3), big.NewInt(-1)},
		{new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)},
	} {
		request.MaxFeePerGas, request.MaxPriorityFeePerGas = tc.cap, tc.tip
		if _, _, err := validateSignTxRequest(request); !errors.Is(err, ErrInvalidSignRequest) {
			t.Fatalf("accepted invalid fees %v/%v: %v", tc.cap, tc.tip, err)
		}
	}
	request.MaxFeePerGas, request.MaxPriorityFeePerGas = big.NewInt(3), big.NewInt(0)
	if _, session, err := validateSignTxRequest(request); err != nil || session.MaxPriorityFeePerGasHex != "0x0" {
		t.Fatalf("zero tip: %+v %v", session, err)
	}
}
