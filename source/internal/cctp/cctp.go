// Package cctp builds Circle CCTP V2 forwarding burns on Ethereum Sepolia.
package cctp

import (
	"errors"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

const (
	OPDomain         uint32 = 2
	ArbitrumDomain   uint32 = 3
	BaseDomain       uint32 = 6
	FastFinality     uint32 = 1000
	StandardFinality uint32 = 2000
)

var (
	ErrBurn = errors.New("cctp: invalid forwarding burn")
	// Messenger and USDC come from the Sepolia protocol list (sepolia.json, section cctp).
	Messenger, USDC = sepoliaPins()
	Hook            = [32]byte{0x63, 0x63, 0x74, 0x70, 0x2d, 0x66, 0x6f, 0x72, 0x77, 0x61, 0x72, 0x64}
	Selector        = [4]byte{0x77, 0x9b, 0x43, 0x2d}
)

type Call struct {
	To    core.Address
	Value *big.Int
	Data  []byte
}
type Burn struct {
	Amount            *big.Int
	DestinationDomain uint32
	Owner             core.Address
	MaxFee            *big.Int
	Finality          uint32
}

func (b Burn) Validate() error {
	if b.Amount == nil || b.Amount.Sign() <= 0 || b.Amount.BitLen() > 256 || b.Owner.IsZero() || b.MaxFee == nil || b.MaxFee.Sign() < 0 || b.MaxFee.Cmp(b.Amount) >= 0 || (b.DestinationDomain != OPDomain && b.DestinationDomain != ArbitrumDomain && b.DestinationDomain != BaseDomain) || (b.Finality != FastFinality && b.Finality != StandardFinality) {
		return ErrBurn
	}
	return nil
}
func BuildBurn(chain core.ChainID, b Burn) (Call, error) {
	if chain != core.Sepolia || b.Validate() != nil {
		return Call{}, ErrBurn
	}
	data := append([]byte{}, Selector[:]...)
	zero := make([]byte, 32)
	for _, w := range [][]byte{word(b.Amount), word(new(big.Int).SetUint64(uint64(b.DestinationDomain))), addrWord(b.Owner), addrWord(USDC), zero, word(b.MaxFee), word(new(big.Int).SetUint64(uint64(b.Finality))), word(big.NewInt(256)), word(big.NewInt(32)), Hook[:]} {
		data = append(data, w...)
	}
	return Call{Messenger, new(big.Int), data}, nil
}
func BuildApprove(chain core.ChainID, amount *big.Int) (Call, error) {
	if chain != core.Sepolia || amount == nil || amount.Sign() <= 0 {
		return Call{}, ErrBurn
	}
	data := []byte{0x09, 0x5e, 0xa7, 0xb3}
	data = append(data, addrWord(Messenger)...)
	data = append(data, word(amount)...)
	return Call{USDC, new(big.Int), data}, nil
}
func word(n *big.Int) []byte         { return n.FillBytes(make([]byte, 32)) }
func addrWord(a core.Address) []byte { w := make([]byte, 32); copy(w[12:], a[:]); return w }

// sepoliaPins reads TokenMessenger and USDC from the embedded Sepolia protocol list. Its
// tests parse the list, so a failure here is a build defect.
func sepoliaPins() (core.Address, core.Address) {
	p, err := registry.LoadProtocols(core.Sepolia)
	if err != nil || p.CCTP == nil {
		panic(fmt.Sprintf("cctp: Sepolia protocol list has no cctp section: %v", err))
	}
	return p.CCTP.TokenMessenger, p.CCTP.USDC
}
