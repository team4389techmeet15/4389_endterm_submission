// Package xchain builds canonical OP Stack ETH deposits from Sepolia. The
// destination definitions are read-only and never extend core.ChainID.Validate.
package xchain

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

const (
	BaseSepolia            = registry.BaseSepolia
	OPSepolia              = registry.OPSepolia
	ArbitrumSepolia        = registry.ArbitrumSepolia
	DepositGas      uint64 = 200000
)

type Destination struct {
	Name                      string
	ChainID                   uint64
	Bridge, Portal, Messenger core.Address
}
type Call struct {
	To    core.Address
	Value *big.Int
	Data  []byte
}
type Log struct {
	Address core.Address
	Topics  [][32]byte
	Data    []byte
}

var (
	ErrChain                   = errors.New("bridge: signing chain must be Ethereum Sepolia")
	ErrDeposit                 = errors.New("bridge: invalid deposit")
	destinations               = sepoliaDestinations()
	selector                   = []byte{0x9a, 0x2a, 0xc6, 0xd5}
	retryableSelector          = []byte{0x6e, 0x6e, 0x8a, 0x6a}
	TopicETHDeposit            = topic("35d79ab81f2b2017e19afb5c5571778877782d7a8786f5907f93b0f4702f4f23")
	TopicTransactionDeposited  = topic("b3813568d9991fc951961fcb4c784893574240a28925604d09fc577c55bb7c32")
	TopicInboxMessageDelivered = topic("ff64905f73a67fb594e0f940a8075a860db489ad991e032f48c81123eb52d60b")
)

// sepoliaDestinations reads the deposit contracts from the Sepolia protocol list
// (internal/chain/registry/protocols/sepolia.json). The list is embedded and its tests
// parse it, so a failure here is a build defect.
func sepoliaDestinations() map[uint64]Destination {
	p, err := registry.LoadProtocols(core.Sepolia)
	if err != nil || p.Bridges == nil {
		panic(fmt.Sprintf("xchain: Sepolia protocol list has no canonical bridges: %v", err))
	}
	b := p.Bridges
	return map[uint64]Destination{
		BaseSepolia:     {"Base Sepolia", BaseSepolia, b.BaseSepolia.StandardBridge, b.BaseSepolia.Portal, b.BaseSepolia.Messenger},
		OPSepolia:       {"OP Sepolia", OPSepolia, b.OPSepolia.StandardBridge, b.OPSepolia.Portal, b.OPSepolia.Messenger},
		ArbitrumSepolia: {"Arbitrum Sepolia", ArbitrumSepolia, b.ArbitrumSepolia.Inbox, b.ArbitrumSepolia.Bridge, core.Address{}},
	}
}

func DestinationFor(id uint64) (Destination, bool) { d, ok := destinations[id]; return d, ok }

func BuildDeposit(signingChain core.ChainID, destination uint64, owner core.Address, amount *big.Int) (Call, error) {
	if signingChain != core.Sepolia {
		return Call{}, ErrChain
	}
	d, ok := destinations[destination]
	// Any positive amount is allowed (DA-92); balance and simulation checks bound it.
	if !ok || destination == ArbitrumSepolia || owner.IsZero() || !validAmount(amount) {
		return Call{}, ErrDeposit
	}
	data := append([]byte{}, selector...)
	data = append(data, addressWord(owner)...)
	data = append(data, new(big.Int).SetUint64(DepositGas).FillBytes(make([]byte, 32))...)
	data = append(data, new(big.Int).SetUint64(96).FillBytes(make([]byte, 32))...)
	data = append(data, make([]byte, 32)...)
	return Call{To: d.Bridge, Value: new(big.Int).Set(amount), Data: data}, nil
}

type RetryableFees struct {
	MaxSubmissionCost, MaxFeePerGas *big.Int
	GasLimit                        uint64
}

func BuildArbitrumDeposit(signingChain core.ChainID, owner core.Address, amount *big.Int, fees RetryableFees) (Call, error) {
	if signingChain != core.Sepolia {
		return Call{}, ErrChain
	}
	d := destinations[ArbitrumSepolia]
	if owner.IsZero() || !validAmount(amount) || fees.MaxSubmissionCost == nil || fees.MaxSubmissionCost.Sign() <= 0 || fees.MaxFeePerGas == nil || fees.MaxFeePerGas.Sign() <= 0 || fees.MaxFeePerGas.Cmp(big.NewInt(1e9)) > 0 || fees.GasLimit != 100000 {
		return Call{}, ErrDeposit
	}
	data := append([]byte{}, retryableSelector...)
	for _, w := range [][]byte{addressWord(owner), bigWord(amount), bigWord(fees.MaxSubmissionCost), addressWord(owner), addressWord(owner), uintWord(fees.GasLimit), bigWord(fees.MaxFeePerGas), uintWord(256), uintWord(0)} {
		data = append(data, w...)
	}
	value := new(big.Int).Mul(new(big.Int).SetUint64(fees.GasLimit), fees.MaxFeePerGas)
	value.Add(value, fees.MaxSubmissionCost)
	value.Add(value, amount)
	return Call{To: d.Bridge, Value: value, Data: data}, nil
}

func DecodeArbitrumDeposit(owner core.Address, amount *big.Int, call Call) error {
	if len(call.Data) != 4+9*32 || !bytes.Equal(call.Data[:4], retryableSelector) || call.To != destinations[ArbitrumSepolia].Bridge {
		return ErrDeposit
	}
	w := func(i int) []byte { return call.Data[4+i*32 : 4+(i+1)*32] }
	same := func(i int) bool { return bytes.Equal(w(i), addressWord(owner)) }
	if !same(0) || !same(3) || !same(4) || new(big.Int).SetBytes(w(1)).Cmp(amount) != 0 || new(big.Int).SetBytes(w(5)).Cmp(big.NewInt(100000)) != 0 || new(big.Int).SetBytes(w(6)).Cmp(big.NewInt(1e9)) > 0 || new(big.Int).SetBytes(w(7)).Cmp(big.NewInt(256)) != 0 || new(big.Int).SetBytes(w(8)).Sign() != 0 {
		return ErrDeposit
	}
	want := new(big.Int).Add(new(big.Int).Set(amount), new(big.Int).SetBytes(w(2)))
	want.Add(want, new(big.Int).Mul(big.NewInt(100000), new(big.Int).SetBytes(w(6))))
	if call.Value == nil || call.Value.Cmp(want) != 0 {
		return ErrDeposit
	}
	return nil
}

func DecodeDeposit(destination uint64, owner core.Address, call Call) error {
	d, ok := destinations[destination]
	if !ok || call.To != d.Bridge || call.Value == nil {
		return ErrDeposit
	}
	want, err := BuildDeposit(core.Sepolia, destination, owner, call.Value)
	if err != nil || !bytes.Equal(want.Data, call.Data) {
		return ErrDeposit
	}
	return nil
}

func addressWord(a core.Address) []byte { w := make([]byte, 32); copy(w[12:], a[:]); return w }
func bigWord(v *big.Int) []byte         { return v.FillBytes(make([]byte, 32)) }
func uintWord(v uint64) []byte          { return new(big.Int).SetUint64(v).FillBytes(make([]byte, 32)) }
func must(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}
func topic(s string) [32]byte {
	var out [32]byte
	for i := range out {
		for _, c := range s[2*i : 2*i+2] {
			out[i] <<= 4
			if c >= '0' && c <= '9' {
				out[i] |= byte(c - '0')
			} else {
				out[i] |= byte(c - 'a' + 10)
			}
		}
	}
	return out
}

// validAmount accepts any positive amount that fits a uint256 word (DA-92).
func validAmount(amount *big.Int) bool {
	return amount != nil && amount.Sign() > 0 && amount.BitLen() <= 255
}
