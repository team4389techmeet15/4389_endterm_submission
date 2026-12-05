package decode

import (
	"bytes"
	"fmt"
	"math/big"

	"accesslayer/internal/core"
)

// Lido staking call decoding for the wallet bridge (DA-86). It
// shares no code with internal/staking, which builds these calls.

var (
	selLidoSubmit = []byte{0xa1, 0x90, 0x3e, 0xab} // submit(address)
	selWstWrap    = []byte{0xea, 0x59, 0x8c, 0xb0} // wrap(uint256)
	selWstUnwrap  = []byte{0xde, 0x0e, 0x9a, 0x3e} // unwrap(uint256)
)

// LidoCall is a decoded Lido submit, exact approval, wrap, or unwrap.
type LidoCall struct {
	Action  string       // "submit", "approve", "wrap", or "unwrap"
	Spender core.Address // approve only
	Amount  *big.Int     // approve, wrap, unwrap; submit's amount is the ETH value
}

// LidoStakingCall decodes canonical calldata. submit must name no referral.
func LidoStakingCall(data []byte) (LidoCall, error) {
	bad := func(msg string) (LidoCall, error) { return LidoCall{}, fmt.Errorf("%w: lido %s", ErrMalformed, msg) }
	if len(data) < 4 {
		return bad("call")
	}
	switch {
	case bytes.Equal(data[:4], selLidoSubmit) && len(data) == 4+wordSize:
		referral, ok := addr(data[4:])
		if !ok || !referral.IsZero() {
			return bad("submit referral")
		}
		return LidoCall{Action: "submit"}, nil
	case bytes.Equal(data[:4], selERC20Approve) && len(data) == 4+2*wordSize:
		spender, amount, err := ApproveRaw(data)
		if err != nil {
			return bad("approve")
		}
		return LidoCall{Action: "approve", Spender: spender, Amount: amount}, nil
	case bytes.Equal(data[:4], selWstWrap) && len(data) == 4+wordSize:
		return LidoCall{Action: "wrap", Amount: new(big.Int).SetBytes(data[4:])}, nil
	case bytes.Equal(data[:4], selWstUnwrap) && len(data) == 4+wordSize:
		return LidoCall{Action: "unwrap", Amount: new(big.Int).SetBytes(data[4:])}, nil
	}
	return bad("call")
}
