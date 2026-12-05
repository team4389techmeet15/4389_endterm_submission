package decode

import (
	"bytes"
	"fmt"
	"math/big"

	"accesslayer/internal/core"
)

// Aave V3 Pool call decoding for the wallet bridge (DA-85). It shares no code
// with internal/lending, which builds these calls.

var (
	selAaveSupply   = []byte{0x61, 0x7b, 0xa0, 0x37} // supply(address,uint256,address,uint16)
	selAaveWithdraw = []byte{0x69, 0x32, 0x8d, 0xec} // withdraw(address,uint256,address)
)

// AaveCall is a decoded Aave V3 supply, withdraw, or exact approval.
type AaveCall struct {
	Action      string       // "approve", "supply", or "withdraw"
	Asset       core.Address // supply and withdraw: the reserve's underlying token
	Spender     core.Address // approve: the pool
	Amount      *big.Int
	Beneficiary core.Address // supply: onBehalfOf; withdraw: to
}

// AaveV3Call decodes a canonical approve, supply (referral code zero), or withdraw.
func AaveV3Call(data []byte) (AaveCall, error) {
	bad := func(msg string) (AaveCall, error) { return AaveCall{}, fmt.Errorf("%w: aave %s", ErrMalformed, msg) }
	switch {
	case len(data) == 4+2*wordSize && bytes.Equal(data[:4], selERC20Approve):
		spender, amount, err := ApproveRaw(data)
		if err != nil {
			return bad("approve")
		}
		return AaveCall{Action: "approve", Spender: spender, Amount: amount}, nil
	case len(data) == 4+4*wordSize && bytes.Equal(data[:4], selAaveSupply):
		asset, ok1 := addr(data[4 : 4+wordSize])
		who, ok2 := addr(data[4+2*wordSize : 4+3*wordSize])
		referral, ok3 := u64(data[4+3*wordSize:])
		if !ok1 || !ok2 || !ok3 || referral != 0 {
			return bad("supply fields")
		}
		return AaveCall{Action: "supply", Asset: asset, Amount: new(big.Int).SetBytes(data[4+wordSize : 4+2*wordSize]), Beneficiary: who}, nil
	case len(data) == 4+3*wordSize && bytes.Equal(data[:4], selAaveWithdraw):
		asset, ok1 := addr(data[4 : 4+wordSize])
		to, ok2 := addr(data[4+2*wordSize:])
		if !ok1 || !ok2 {
			return bad("withdraw fields")
		}
		return AaveCall{Action: "withdraw", Asset: asset, Amount: new(big.Int).SetBytes(data[4+wordSize : 4+2*wordSize]), Beneficiary: to}, nil
	}
	return bad("call")
}
