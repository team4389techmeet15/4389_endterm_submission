package decode

import (
	"bytes"
	"encoding/binary"
	"github.com/ethereum/go-ethereum/crypto"
	"math/big"
	"sync"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// lpVenue is the Sepolia V3 venue of the protocol list: the position manager and the pools
// whose tokens a position may hold.
var lpVenue = sync.OnceValue(func() registry.V3TradeVenue {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		return registry.V3TradeVenue{}
	}
	v, _ := reg.V3TradeVenue()
	return v
})

// LP independently enforces the Sepolia NFPM ABI, pool, recipient and deadline.
func LP(kind string, to, owner core.Address, data []byte, now time.Time) error {
	v := lpVenue()
	lpManager := v.PositionManager
	if lpManager.IsZero() || len(v.Pools) == 0 {
		return ErrMalformed
	}
	if kind == "lp_approve" {
		spender, amount, err := ApproveRaw(data)
		if err != nil || !v.Pools[0].Has(to) || spender != lpManager || amount.Sign() <= 0 {
			return ErrMalformed
		}
		return nil
	}
	if to != lpManager || owner.IsZero() || len(data) < 4 {
		return ErrMalformed
	}
	shape := func(sig string, words int) bool {
		return len(data) == 4+words*32 && bytes.Equal(data[:4], lpSelector(sig))
	}
	word := func(i int) []byte { return data[4+i*32 : 4+(i+1)*32] }
	n := func(i int) *big.Int { return new(big.Int).SetBytes(word(i)) }
	signer := func(i int) bool { got, ok := addr(word(i)); return ok && got == owner }
	deadline := func(i int) bool {
		d := n(i)
		return d.IsInt64() && d.Int64() > now.Unix() && d.Int64() <= now.Add(10*time.Minute).Unix()
	}
	minima := func(i, j int) bool { return n(i).Sign() > 0 || n(j).Sign() > 0 }
	switch kind {
	case "lp_mint":
		if !shape("mint((address,address,uint24,int24,int24,uint256,uint256,uint256,uint256,address,uint256))", 11) {
			return ErrMalformed
		}
		a, aOK := addr(word(0))
		b, bOK := addr(word(1))
		lo, loOK := lpInt(word(3))
		hi, hiOK := lpInt(word(4))
		var spacing int32
		if n(2).BitLen() <= 24 {
			spacing = map[uint64]int32{100: 1, 500: 10, 3000: 60, 10000: 200}[n(2).Uint64()]
		}
		if aOK && bOK && a == v.Pools[0].Token0 && b == v.Pools[0].Token1 && loOK && hiOK && lo >= -887272 && hi <= 887272 &&
			lo < hi && spacing != 0 && lo%spacing == 0 && hi%spacing == 0 && minima(7, 8) &&
			n(7).Cmp(n(5)) <= 0 && n(8).Cmp(n(6)) <= 0 && signer(9) && deadline(10) {
			return nil
		}
	case "lp_increase":
		if shape("increaseLiquidity((uint256,uint256,uint256,uint256,uint256,uint256))", 6) &&
			n(0).Sign() > 0 && minima(3, 4) && n(3).Cmp(n(1)) <= 0 && n(4).Cmp(n(2)) <= 0 && deadline(5) {
			return nil
		}
	case "lp_collect":
		if shape("collect((uint256,address,uint128,uint128))", 4) && n(0).Sign() > 0 && signer(1) &&
			n(2).BitLen() == 128 && n(3).Cmp(n(2)) == 0 && n(2).Cmp(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 128), big.NewInt(1))) == 0 {
			return nil
		}
	case "lp_burn":
		if shape("burn(uint256)", 1) && n(0).Sign() > 0 {
			return nil
		}
	case "lp_decrease":
		if !shape("multicall(bytes[])", 17) || !lpWordEq(n(0), 32) || !lpWordEq(n(1), 2) || !lpWordEq(n(2), 64) ||
			!lpWordEq(n(3), 288) || !lpWordEq(n(4), 164) || !lpWordEq(n(11), 132) {
			return ErrMalformed
		}
		d := data[4+5*32 : 4+5*32+164]
		c := data[4+12*32 : 4+12*32+132]
		if !bytes.Equal(d[:4], lpSelector("decreaseLiquidity((uint256,uint128,uint256,uint256,uint256))")) ||
			!bytes.Equal(d[4:36], c[4:36]) || LP("lp_collect", to, owner, c, now) != nil {
			return ErrMalformed
		}
		liq := new(big.Int).SetBytes(d[36:68])
		dl := new(big.Int).SetBytes(d[132:164])
		if liq.Sign() > 0 && liq.BitLen() <= 128 && !bytes.Equal(d[68:132], make([]byte, 64)) &&
			dl.IsInt64() && dl.Int64() > now.Unix() && dl.Int64() <= now.Add(10*time.Minute).Unix() &&
			bytes.Equal(data[4+5*32+164:4+11*32], make([]byte, 28)) && bytes.Equal(data[4+12*32+132:], make([]byte, 28)) {
			return nil
		}
	}
	return ErrMalformed
}

func lpWordEq(n *big.Int, value int64) bool { return n.Cmp(big.NewInt(value)) == 0 }

func lpInt(w []byte) (int32, bool) {
	if len(w) != wordSize {
		return 0, false
	}
	fill := byte(0)
	if w[0]&0x80 != 0 {
		fill = 0xff
	}
	// An int24 word: every byte above the low three is the sign fill, and the top bit of
	// the low three is the sign too, as the page's decoder requires.
	for _, x := range w[:wordSize-3] {
		if x != fill {
			return 0, false
		}
	}
	if (w[wordSize-3]&0x80 != 0) != (fill == 0xff) {
		return 0, false
	}
	return int32(binary.BigEndian.Uint32(w[wordSize-4:])), true
}
func lpSelector(sig string) []byte { return crypto.Keccak256([]byte(sig))[:4] }
