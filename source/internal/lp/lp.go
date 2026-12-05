// Package lp builds calls to the Sepolia V3 position manager of the protocol list.
package lp

import (
	"errors"
	"math/big"
	"sync"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/crypto"
)

// Manager returns the position manager of the Sepolia protocol list, or the zero address
// when the list pins none.
var Manager = sync.OnceValue(func() core.Address {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		return core.Address{}
	}
	v, _ := reg.V3TradeVenue()
	return v.PositionManager
})

var ErrParams = errors.New("invalid V3 liquidity parameters")

type Action struct {
	Kind                                        string
	ID, Amount0, Amount1, Min0, Min1, Liquidity *big.Int
	Fee                                         uint32
	Lower, Upper                                int32
	Deadline                                    uint64
}

func Build(owner core.Address, pool registry.V3Pool, a Action) ([]byte, error) {
	if owner.IsZero() {
		return nil, ErrParams
	}
	word := func(n *big.Int) []byte { return n.FillBytes(make([]byte, 32)) }
	integer := func(n int64) []byte {
		b := big.NewInt(n)
		if n < 0 {
			b.Add(b, new(big.Int).Lsh(big.NewInt(1), 256))
		}
		return word(b)
	}
	address := func(a core.Address) []byte { return word(new(big.Int).SetBytes(a[:])) }
	valid := func(n *big.Int) bool { return n != nil && n.Sign() >= 0 && n.BitLen() <= 256 }
	checkAmounts := func() bool {
		return valid(a.Amount0) && valid(a.Amount1) && valid(a.Min0) && valid(a.Min1) &&
			(a.Min0.Sign() > 0 || a.Min1.Sign() > 0) && a.Min0.Cmp(a.Amount0) <= 0 && a.Min1.Cmp(a.Amount1) <= 0 && a.Deadline > 0
	}
	idValid := valid(a.ID) && a.ID.Sign() > 0
	deadline := word(new(big.Int).SetUint64(a.Deadline))
	max128 := word(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1)))
	collect := func() []byte {
		return Encode("collect((uint256,address,uint128,uint128))", word(a.ID), address(owner), max128, max128)
	}
	switch a.Kind {
	case "mint":
		spacing := map[uint32]int32{100: 1, 500: 10, 3000: 60, 10000: 200}[pool.Fee]
		if !checkAmounts() || spacing == 0 || a.Lower >= a.Upper || a.Lower < -887272 || a.Upper > 887272 || a.Lower%spacing != 0 || a.Upper%spacing != 0 {
			return nil, ErrParams
		}
		return Encode("mint((address,address,uint24,int24,int24,uint256,uint256,uint256,uint256,address,uint256))",
			address(pool.Token0), address(pool.Token1), integer(int64(pool.Fee)), integer(int64(a.Lower)), integer(int64(a.Upper)),
			word(a.Amount0), word(a.Amount1), word(a.Min0), word(a.Min1), address(owner), deadline), nil
	case "increase":
		if !idValid || !checkAmounts() {
			return nil, ErrParams
		}
		return Encode("increaseLiquidity((uint256,uint256,uint256,uint256,uint256,uint256))",
			word(a.ID), word(a.Amount0), word(a.Amount1), word(a.Min0), word(a.Min1), deadline), nil
	case "decrease":
		if !idValid || !valid(a.Liquidity) || a.Liquidity.Sign() == 0 || a.Liquidity.BitLen() > 128 ||
			!valid(a.Min0) || !valid(a.Min1) || (a.Min0.Sign() == 0 && a.Min1.Sign() == 0) || a.Deadline == 0 {
			return nil, ErrParams
		}
		decrease := Encode("decreaseLiquidity((uint256,uint128,uint256,uint256,uint256))", word(a.ID), word(a.Liquidity), word(a.Min0), word(a.Min1), deadline)
		// Dynamic bytes[2] inside multicall(bytes[]). Offsets are relative to
		// the array element head, immediately after its length.
		d, c := dynamic(decrease), dynamic(collect())
		return Encode("multicall(bytes[])", integer(32), integer(2), integer(64), integer(int64(64+len(d))), d, c), nil
	case "collect":
		if idValid {
			return collect(), nil
		}
	case "burn":
		if idValid {
			return Encode("burn(uint256)", word(a.ID)), nil
		}
	}
	return nil, ErrParams
}

func dynamic(data []byte) []byte {
	length := big.NewInt(int64(len(data))).FillBytes(make([]byte, 32))
	out := make([]byte, 32+((len(data)+31)/32)*32)
	copy(out, length)
	copy(out[32:], data)
	return out
}

func Encode(sig string, words ...[]byte) []byte {
	out := append([]byte{}, crypto.Keccak256([]byte(sig))[:4]...)
	for _, w := range words {
		out = append(out, w...)
	}
	return out
}
