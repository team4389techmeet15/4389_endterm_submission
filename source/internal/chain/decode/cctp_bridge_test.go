package decode

import (
	"math/big"
	"testing"

	"accesslayer/internal/cctp"
	"accesslayer/internal/core"
	"accesslayer/internal/xchain"
)

func TestCCTPForwardBurnRefusesEveryBeneficiaryField(t *testing.T) {
	owner := core.Address{19: 1}
	call, err := cctp.BuildBurn(core.Sepolia, cctp.Burn{Amount: big.NewInt(10_000_000), DestinationDomain: cctp.BaseDomain, Owner: owner, MaxFee: big.NewInt(1000), Finality: cctp.FastFinality})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CCTPForwardBurn(call.Data, owner); err != nil {
		t.Fatal(err)
	}
	for _, word := range []int{1, 2, 3, 4, 6, 9} {
		bad := append([]byte(nil), call.Data...)
		bad[4+word*32+31] ^= 1
		if _, err := CCTPForwardBurn(bad, owner); err == nil {
			t.Fatalf("word %d accepted", word)
		}
	}
}

func TestArbitrumOnlyUnsafeRetryableSelector(t *testing.T) {
	owner := core.Address{19: 1}
	call, err := xchain.BuildArbitrumDeposit(core.Sepolia, owner, big.NewInt(1e15), xchain.RetryableFees{MaxSubmissionCost: big.NewInt(1000), MaxFeePerGas: big.NewInt(1e8), GasLimit: 100000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ArbitrumRetryable(call.Data, owner, call.Value); err != nil {
		t.Fatal(err)
	}
	for _, sel := range [][4]byte{{0x43, 0x93, 0x70, 0xb1}, {0x67, 0x9b, 0x6d, 0xed}} {
		bad := append([]byte(nil), call.Data...)
		copy(bad[:4], sel[:])
		if _, err := ArbitrumRetryable(bad, owner, call.Value); err == nil {
			t.Fatalf("selector %x accepted", sel)
		}
	}
	for _, word := range []int{0, 3, 4} {
		bad := append([]byte(nil), call.Data...)
		bad[4+word*32+31] ^= 1
		if _, err := ArbitrumRetryable(bad, owner, call.Value); err == nil {
			t.Fatalf("beneficiary word %d accepted", word)
		}
	}
}
