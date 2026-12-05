package decode

import (
	"bytes"
	"fmt"
	"math/big"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"
)

// Uniswap V3 liquidity calls to the NonfungiblePositionManager (Proposal DA-113). A mint
// and a collect pay the recipient, which must be the sender; a decrease runs only as
// multicall(decreaseLiquidity, collect) of one position, so the removed tokens reach the
// sender in the same call.

// PositionCall holds the position fields of a V3 liquidity call. TokenID is zero for a
// mint, whose ID the manager assigns.
type PositionCall struct {
	TokenID, Liquidity core.Units
	Amount0, Amount1   core.Units
	Min0, Min1         core.Units
	Lower, Upper       int32
}

// Selectors of the position manager calls. positions_test.go recomputes each from its sig.
var (
	selectorV3Mint     = [4]byte{0x88, 0x31, 0x64, 0x56}
	selectorV3Increase = [4]byte{0x21, 0x9f, 0x5d, 0x17}
	selectorV3Decrease = [4]byte{0x0c, 0x49, 0xcc, 0xbe}
	selectorV3Collect  = [4]byte{0xfc, 0x6f, 0x78, 0x65}
	selectorV3Burn     = [4]byte{0x42, 0x96, 0x6c, 0x68}
	selectorMulticall  = [4]byte{0xac, 0x96, 0x50, 0xd8}
)

const v3MaxTick = 887272

// v3TickSpacing is the tick spacing of each fee tier.
var v3TickSpacing = map[uint64]int32{100: 1, 500: 10, 3000: 60, 10000: 200}

// staticV3Call checks the selector, the exact length and the zero value of a static call.
func staticV3Call(p chain.Payload, selector [4]byte, words int, what string) (defiArgs, error) {
	if len(p.Data) != 4+words*wordSize || [4]byte(p.Data[:4]) != selector {
		return defiArgs{}, malformed(fmt.Sprintf("%s expects %d argument words", what, words))
	}
	if !p.Value.IsZero() {
		return defiArgs{}, malformed(what + " must not carry value")
	}
	return defiArgs{b: p.Data[4:]}, nil
}

// tick reads an int24 word in two's complement within the V3 tick range.
func (a *defiArgs) tick(i int) int32 {
	t, ok := lpInt(a.word(i))
	if !ok || t < -v3MaxTick || t > v3MaxTick {
		a.fail(fmt.Sprintf("word %d: not an int24 tick", i))
	}
	return t
}

// u128 reads a uint128 word above zero.
func (a *defiArgs) u128(i int) core.Units {
	if !bytes.Equal(a.word(i)[:16], make([]byte, 16)) {
		a.fail(fmt.Sprintf("word %d: above 2^128-1", i))
		return core.Units{}
	}
	return a.amount(i)
}

// checkDeposit requires at least one amount, and minimums that are not above their
// amounts with at least one above zero, as lp.Build does.
func (a *defiArgs) checkDeposit(pc PositionCall) {
	a0, a1, m0, m1 := pc.Amount0.BigInt(), pc.Amount1.BigInt(), pc.Min0.BigInt(), pc.Min1.BigInt()
	if (a0.Sign() == 0 && a1.Sign() == 0) || (m0.Sign() == 0 && m1.Sign() == 0) || m0.Cmp(a0) > 0 || m1.Cmp(a1) > 0 {
		a.fail("liquidity amounts and minimums")
	}
}

func decodeV3Mint(p chain.Payload, _ Targets) (DefiCall, error) {
	args, err := staticV3Call(p, selectorV3Mint, 11, "mint")
	if err != nil {
		return DefiCall{}, err
	}
	c := DefiCall{Kind: KindV3Mint, Target: p.To, TokenIn: args.address(0), TokenOut: args.address(1)}
	fee := args.narrow(2, 24)
	spacing := v3TickSpacing[fee]
	c.Fee = uint32(fee)
	c.Position = PositionCall{Lower: args.tick(3), Upper: args.tick(4), Amount0: args.allowance(5), Amount1: args.allowance(6),
		Min0: args.allowance(7), Min1: args.allowance(8)}
	c.Recipient = args.address(9)
	c.Deadline = args.positive(10, 64)
	args.checkDeposit(c.Position)
	if spacing == 0 || c.Position.Lower >= c.Position.Upper || c.Position.Lower%spacing != 0 || c.Position.Upper%spacing != 0 {
		args.fail("mint fee tier or tick range")
	}
	if bytes.Compare(c.TokenIn[:], c.TokenOut[:]) >= 0 {
		args.fail("mint tokens out of pool order")
	}
	if args.err != nil {
		return DefiCall{}, args.err
	}
	return c, nil
}

func decodeV3Increase(p chain.Payload, _ Targets) (DefiCall, error) {
	args, err := staticV3Call(p, selectorV3Increase, 6, "increaseLiquidity")
	if err != nil {
		return DefiCall{}, err
	}
	c := DefiCall{Kind: KindV3Increase, Target: p.To, Position: PositionCall{TokenID: args.amount(0), Amount0: args.allowance(1),
		Amount1: args.allowance(2), Min0: args.allowance(3), Min1: args.allowance(4)}}
	c.Deadline = args.positive(5, 64)
	args.checkDeposit(c.Position)
	if args.err != nil {
		return DefiCall{}, args.err
	}
	return c, nil
}

func decodeV3Collect(p chain.Payload, _ Targets) (DefiCall, error) {
	args, err := staticV3Call(p, selectorV3Collect, 4, "collect")
	if err != nil {
		return DefiCall{}, err
	}
	c := DefiCall{Kind: KindV3Collect, Target: p.To, Position: PositionCall{TokenID: args.amount(0)}, Recipient: args.address(1)}
	max128 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))
	if args.u128(2).BigInt().Cmp(max128) != 0 || args.u128(3).BigInt().Cmp(max128) != 0 {
		args.fail("collect must take every owed token")
	}
	if args.err != nil {
		return DefiCall{}, args.err
	}
	return c, nil
}

func decodeV3Burn(p chain.Payload, _ Targets) (DefiCall, error) {
	args, err := staticV3Call(p, selectorV3Burn, 1, "burn")
	if err != nil {
		return DefiCall{}, err
	}
	c := DefiCall{Kind: KindV3Burn, Target: p.To, Position: PositionCall{TokenID: args.amount(0)}}
	if args.err != nil {
		return DefiCall{}, args.err
	}
	return c, nil
}

// decodeV3DecreaseCollect reads multicall(bytes[]) of exactly two calls: decreaseLiquidity
// of one position, then a collect of every owed token of that same position. The layout is
// the canonical ABI encoding that lp.Build writes: 17 words.
func decodeV3DecreaseCollect(p chain.Payload, t Targets) (DefiCall, error) {
	args, err := staticV3Call(p, selectorMulticall, 17, "multicall")
	if err != nil {
		return DefiCall{}, err
	}
	const decLen, colLen = 4 + 5*wordSize, 4 + 4*wordSize
	for i, want := range map[int]uint64{0: 32, 1: 2, 2: 64, 3: 64 + 7*wordSize, 4: decLen, 11: colLen} {
		if !args.holds(i, want) {
			return DefiCall{}, malformed("multicall must hold decreaseLiquidity then collect")
		}
	}
	dec, col := args.b[5*wordSize:5*wordSize+decLen], args.b[12*wordSize:12*wordSize+colLen]
	if !bytes.Equal(args.b[5*wordSize+decLen:11*wordSize], make([]byte, 6*wordSize-decLen)) ||
		!bytes.Equal(args.b[12*wordSize+colLen:], make([]byte, 5*wordSize-colLen)) {
		return DefiCall{}, malformed("multicall padding")
	}
	if [4]byte(dec[:4]) != selectorV3Decrease {
		return DefiCall{}, malformed("multicall must start with decreaseLiquidity")
	}
	d := defiArgs{b: dec[4:]}
	c := DefiCall{Kind: KindV3DecreaseCollect, Target: p.To,
		Position: PositionCall{TokenID: d.amount(0), Liquidity: d.u128(1), Min0: d.allowance(2), Min1: d.allowance(3)}}
	c.Deadline = d.positive(4, 64)
	if d.err != nil {
		return DefiCall{}, d.err
	}
	if c.Position.Min0.IsZero() && c.Position.Min1.IsZero() {
		return DefiCall{}, malformed("decrease needs a minimum above zero")
	}
	collect, err := decodeV3Collect(chain.Payload{ChainID: p.ChainID, From: p.From, To: p.To, Data: col}, t)
	if err != nil {
		return DefiCall{}, err
	}
	if collect.Position.TokenID != c.Position.TokenID {
		return DefiCall{}, malformed("collect names another position")
	}
	c.Recipient = collect.Recipient
	return c, nil
}
