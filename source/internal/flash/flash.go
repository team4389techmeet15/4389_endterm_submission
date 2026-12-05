// Package flash builds and validates the Sepolia flash-arbitrage calls approved
// by DA-87. It performs no I/O and accepts no venue address from callers.
package flash

import (
	"errors"
	"math/big"
	"sync"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

type Source uint8

const (
	Balancer Source = iota
	Uniswap
)

// Deployment holds the Sepolia contracts of flash arbitrage. Every address comes from the
// Sepolia registry (internal/chain/registry/protocols/sepolia.json and the Uniswap V3 venue).
type Deployment struct {
	Vault, FeesCollector, Router, WETH9, USDC, Create2Deployer core.Address
	Pools                                                      map[uint32]core.Address
}

type Plan struct {
	Source            Source
	LoanFee           uint32
	BorrowToken       core.Address
	Amount            *big.Int
	BuyFee, SellFee   uint32
	MinMid, MinProfit *big.Int
	Deadline          uint64
}

type Call struct {
	To    core.Address
	Value *big.Int
	Data  []byte
}

var (
	ErrChain    = errors.New("flash: unsupported chain")
	ErrPlan     = errors.New("flash: invalid plan")
	runSelector = [4]byte{0x0b, 0xa9, 0x0a, 0x59}
	// sepolia reads the deployment once from the embedded Sepolia registry.
	sepolia = sync.OnceValues(func() (Deployment, error) {
		p, err := registry.LoadProtocols(core.Sepolia)
		if err != nil || p.Flash == nil {
			return Deployment{}, ErrChain
		}
		reg, err := registry.Load(core.Sepolia)
		if err != nil {
			return Deployment{}, ErrChain
		}
		venue, ok := reg.V3TradeVenue()
		usdc, listed := reg.BySymbol("USDC")
		if !ok || !listed {
			return Deployment{}, ErrChain
		}
		d := Deployment{Vault: p.Flash.BalancerVault, FeesCollector: p.Flash.BalancerFeesCollector, Router: venue.Router,
			WETH9: venue.WETH9, USDC: usdc.Address, Create2Deployer: p.Flash.Create2Deployer, Pools: map[uint32]core.Address{}}
		for _, pool := range venue.Pools {
			d.Pools[pool.Fee] = pool.Address
		}
		return d, nil
	})
)

// Sepolia returns the deployment for a Sepolia run or an Anvil fork of Sepolia.
func Sepolia(chain core.ChainID) (Deployment, error) {
	if chain != core.Sepolia && chain != core.Anvil {
		return Deployment{}, ErrChain
	}
	return sepolia()
}

func (p Plan) Validate(d Deployment, now uint64) error {
	positive := func(n *big.Int) bool { return n != nil && n.Sign() > 0 && n.BitLen() <= 256 }
	_, buy := d.Pools[p.BuyFee]
	_, sell := d.Pools[p.SellFee]
	if p.Source > Uniswap || (p.BorrowToken != d.USDC && p.BorrowToken != d.WETH9) || !positive(p.Amount) || !positive(p.MinMid) || !positive(p.MinProfit) || !buy || !sell || p.BuyFee == p.SellFee || p.Deadline <= now {
		return ErrPlan
	}
	// Only Uniswap V3 pools lend. The receiver contract keeps its Balancer path, because its
	// pinned bytecode is what users deploy, but the app never builds a Balancer run.
	if p.Source != Uniswap {
		return ErrPlan
	}
	if p.Source == Uniswap {
		if _, ok := d.Pools[p.LoanFee]; !ok || p.LoanFee == p.BuyFee || p.LoanFee == p.SellFee {
			return ErrPlan
		}
	}
	return nil
}

func BuildRun(chain core.ChainID, receiver core.Address, p Plan, now uint64) (Call, error) {
	d, err := Sepolia(chain)
	if err != nil {
		return Call{}, err
	}
	if receiver.IsZero() || p.Validate(d, now) != nil {
		return Call{}, ErrPlan
	}
	data := append([]byte{}, runSelector[:]...)
	for _, w := range [][]byte{wordU64(uint64(p.Source)), wordU64(uint64(p.LoanFee)), wordAddress(p.BorrowToken), wordBig(p.Amount), wordU64(uint64(p.BuyFee)), wordU64(uint64(p.SellFee)), wordBig(p.MinMid), wordBig(p.MinProfit), wordU64(p.Deadline)} {
		data = append(data, w...)
	}
	return Call{To: receiver, Value: new(big.Int), Data: data}, nil
}

// Create2Address computes the receiver address for creationCode and owner.
func Create2Address(owner core.Address, creationCode []byte) (core.Address, error) {
	if owner.IsZero() || len(creationCode) == 0 {
		return core.Address{}, ErrPlan
	}
	init := append(append([]byte{}, creationCode...), wordAddress(owner)...)
	salt := wordAddress(owner)
	h := keccak(init)
	d, err := sepolia()
	if err != nil {
		return core.Address{}, err
	}
	pre := append([]byte{0xff}, d.Create2Deployer[:]...)
	pre = append(pre, salt...)
	pre = append(pre, h[:]...)
	sum := keccak(pre)
	var out core.Address
	copy(out[:], sum[12:])
	return out, nil
}

func BuildDeploy(chain core.ChainID, owner core.Address, creationCode []byte) (Call, core.Address, error) {
	d, err := Sepolia(chain)
	if err != nil {
		return Call{}, core.Address{}, err
	}
	receiver, err := Create2Address(owner, creationCode)
	if err != nil {
		return Call{}, core.Address{}, err
	}
	data := append(wordAddress(owner), creationCode...)
	data = append(data, wordAddress(owner)...)
	return Call{To: d.Create2Deployer, Value: new(big.Int), Data: data}, receiver, nil
}

func wordAddress(a core.Address) []byte { w := make([]byte, 32); copy(w[12:], a[:]); return w }
func wordU64(v uint64) []byte           { return new(big.Int).SetUint64(v).FillBytes(make([]byte, 32)) }
func wordBig(v *big.Int) []byte         { return v.FillBytes(make([]byte, 32)) }
func keccak(b []byte) [32]byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(b)
	var out [32]byte
	h.Sum(out[:0])
	return out
}
