// Package gmx builds the narrow DA-91 GMX V2 calls allowed on Arbitrum Sepolia.
package gmx

import (
	"errors"
	"math/big"

	"accesslayer/internal/core"
)

const ChainID core.ChainID = 421614

var (
	ErrOrder       = errors.New("gmx: invalid order")
	ExchangeRouter = mustAddress("0x3Fb6d5429612588510341eA60AacC282dB264295")
	OrderVault     = mustAddress("0x1b8AC606de71686fd2a1AEDEcb6E0EFba28909a2")
	DataStore      = mustAddress("0xCF4c2C4c53157BcC01A596e3788fFF69cBBCD201")
	Reader         = mustAddress("0x1543f5e73b9d329d7DE25ADC98120F13D29bC53b")
	OrderHandler   = mustAddress("0x396B1897854714A7E3896F9a5C4864CdB8879054")
	RoleStore      = mustAddress("0x433E3C47885b929aEcE4149E3c835E565a20D95c")
	EventEmitter   = mustAddress("0xa973c2692C1556E1a3d478e745e9a75624AEDc73")
	WETH           = mustAddress("0x980B62Da83eFf3D4576C647993b0c1D7faf17c73")
	ETHMarket      = mustAddress("0xb6fC4C9eB02C35A134044526C62bb15014Ac0Bcc")
	BTCMarket      = mustAddress("0x3A83246bDDD60c4e71c91c10D9A66Fd64399bBCf")
)

type Kind uint8

const (
	MarketIncrease   Kind = 2
	MarketDecrease   Kind = 4
	LimitDecrease    Kind = 5
	StopLossDecrease Kind = 6
)

type Order struct {
	Owner, Market                                                            core.Address
	Kind                                                                     Kind
	IsLong                                                                   bool
	CollateralWei, SizeDeltaUSD, TriggerPrice, AcceptablePrice, ExecutionFee *big.Int
}

type Call struct {
	To    core.Address
	Value *big.Int
	Data  []byte
}

func BuildOrder(o Order) (Call, error) {
	if err := o.validate(); err != nil {
		return Call{}, err
	}
	collateral := new(big.Int)
	if o.Kind == MarketIncrease {
		collateral.Set(o.CollateralWei)
	}
	create := append([]byte{0xf5, 0x9c, 0x48, 0xeb}, encodeCreateOrder(o, collateral)...)
	total := new(big.Int).Add(o.ExecutionFee, collateral)
	send := append([]byte{0x7d, 0x39, 0xaa, 0xf1}, addressWord(OrderVault)...)
	send = append(send, uintWord(total)...)
	data := append([]byte{0xac, 0x96, 0x50, 0xd8}, encodeBytesArray([][]byte{send, create})...)
	return Call{ExchangeRouter, total, data}, nil
}

func BuildCancel(key [32]byte) (Call, error) {
	if key == ([32]byte{}) {
		return Call{}, ErrOrder
	}
	return Call{ExchangeRouter, new(big.Int), append([]byte{0x74, 0x89, 0xec, 0x23}, key[:]...)}, nil
}

func (o Order) validate() error {
	positive := func(n *big.Int) bool { return n != nil && n.Sign() > 0 }
	if o.Owner.IsZero() || (o.Market != ETHMarket && o.Market != BTCMarket) || (o.Kind != MarketIncrease && o.Kind != MarketDecrease && o.Kind != LimitDecrease && o.Kind != StopLossDecrease) || !positive(o.SizeDeltaUSD) || !positive(o.AcceptablePrice) || !positive(o.ExecutionFee) || o.ExecutionFee.Cmp(big.NewInt(5e15)) > 0 {
		return ErrOrder
	}
	if o.Kind == MarketIncrease {
		if !positive(o.CollateralWei) {
			return ErrOrder
		}
	} else if o.CollateralWei == nil || o.CollateralWei.Sign() != 0 {
		return ErrOrder
	}
	if (o.Kind == LimitDecrease || o.Kind == StopLossDecrease) && !positive(o.TriggerPrice) {
		return ErrOrder
	}
	return nil
}

func mustAddress(s string) core.Address {
	a, e := core.ParseAddress(s)
	if e != nil {
		panic(e)
	}
	return a
}
