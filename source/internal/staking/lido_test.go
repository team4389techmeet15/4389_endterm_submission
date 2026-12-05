package staking

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

func TestSepoliaOnly(t *testing.T) {
	if _, err := Sepolia(core.Sepolia); err != nil {
		t.Fatal(err)
	}
	for _, c := range []core.ChainID{core.Anvil, core.ChainID(1), core.ChainID(17000)} {
		if _, err := Sepolia(c); !errors.Is(err, ErrChain) {
			t.Errorf("chain %d: %v", c, err)
		}
		if _, err := Build(c, ActionStake, core.Address{19: 1}, core.UnitsFromUint64(1)); !errors.Is(err, ErrChain) {
			t.Errorf("Build on chain %d: %v", c, err)
		}
	}
}

// TestBuildDecodesIndependently checks every built call against the bridge's
// decoder in internal/chain/decode, which shares no code with this package.
func TestBuildDecodesIndependently(t *testing.T) {
	l, _ := Sepolia(core.Sepolia)
	owner := core.Address{19: 0x42}
	amount := core.UnitsFromUint64(1_234_567_890)
	cases := []struct {
		action string
		to     core.Address
		value  int64
	}{
		{ActionStake, l.StETH, 1_234_567_890},
		{ActionApprove, l.StETH, 0},
		{ActionWrap, l.WstETH, 0},
		{ActionUnwrap, l.WstETH, 0},
	}
	for _, c := range cases {
		call, err := Build(core.Sepolia, c.action, owner, amount)
		if err != nil {
			t.Fatalf("%s: %v", c.action, err)
		}
		if call.To != c.to || call.Value.Cmp(big.NewInt(c.value)) != 0 {
			t.Errorf("%s: to %s value %s", c.action, call.To.Checksum(), call.Value)
		}
		d, err := decode.LidoStakingCall(call.Data)
		if err != nil || d.Action != c.action {
			t.Fatalf("%s: decoded %+v, %v", c.action, d, err)
		}
		if c.action != ActionStake && d.Amount.Cmp(amount.BigInt()) != 0 {
			t.Errorf("%s: amount %s", c.action, d.Amount)
		}
		if c.action == ActionApprove && d.Spender != l.WstETH {
			t.Errorf("approve spender %s, want wstETH", d.Spender.Checksum())
		}
	}
}

func TestBuildRefusals(t *testing.T) {
	owner := core.Address{19: 1}
	if _, err := Build(core.Sepolia, "withdraw", owner, core.UnitsFromUint64(1)); !errors.Is(err, ErrAction) {
		t.Errorf("withdraw: %v", err)
	}
	if _, err := Build(core.Sepolia, ActionStake, owner, core.ZeroUnits()); !errors.Is(err, ErrAction) {
		t.Errorf("zero amount: %v", err)
	}
	if _, err := Build(core.Sepolia, ActionStake, core.Address{}, core.UnitsFromUint64(1)); !errors.Is(err, ErrAction) {
		t.Errorf("zero signer: %v", err)
	}
	// A submit with a referral is not canonical.
	call, _ := Build(core.Sepolia, ActionStake, owner, core.UnitsFromUint64(1))
	call.Data[35] = 1
	if _, err := decode.LidoStakingCall(call.Data); err == nil {
		t.Error("submit with a referral decoded")
	}
}

func TestMatchesReceipt(t *testing.T) {
	l, _ := Sepolia(core.Sepolia)
	owner := core.Address{19: 0x42}
	other := core.Address{19: 0x43}
	topic := func(a core.Address) [32]byte { var x [32]byte; copy(x[12:], a[:]); return x }
	amt := func(n int64) []byte { return big.NewInt(n).FillBytes(make([]byte, 32)) }
	amount := core.UnitsFromUint64(1000)
	submitted := Log{l.StETH, [][32]byte{TopicSubmitted, topic(owner)}, append(amt(1000), make([]byte, 32)...)}
	if !MatchesReceipt(l, ActionStake, owner, amount, []Log{submitted}) {
		t.Error("stake event not matched")
	}
	wrong := submitted
	wrong.Topics = [][32]byte{TopicSubmitted, topic(other)}
	if MatchesReceipt(l, ActionStake, owner, amount, []Log{wrong}) {
		t.Error("another sender's stake matched")
	}
	wrap := Log{l.WstETH, [][32]byte{TopicTransfer, {}, topic(owner)}, amt(963)}
	if !MatchesReceipt(l, ActionWrap, owner, amount, []Log{wrap}) {
		t.Error("wrap mint not matched")
	}
	unwrap := Log{l.WstETH, [][32]byte{TopicTransfer, topic(owner), {}}, amt(1000)}
	if !MatchesReceipt(l, ActionUnwrap, owner, amount, []Log{unwrap}) {
		t.Error("unwrap burn not matched")
	}
	unwrap.Data = amt(999)
	if MatchesReceipt(l, ActionUnwrap, owner, amount, []Log{unwrap}) {
		t.Error("unwrap of a different amount matched")
	}
	approve := Log{l.StETH, [][32]byte{topicApproval, topic(owner), topic(l.WstETH)}, amt(1000)}
	if !MatchesReceipt(l, ActionApprove, owner, amount, []Log{approve}) {
		t.Error("approval not matched")
	}
}
