// Package lending describes the approved Aave V3 Sepolia markets (DA-85) and
// builds their supply, withdraw, and exact-approval calls.
package lending

import (
	"context"
	"errors"
	"math/big"
	"strings"

	"accesslayer/internal/core"
)

// Market is one allowlisted Aave V3 reserve.
type Market struct {
	Symbol     string
	Decimals   uint8
	Pool       core.Address
	Underlying core.Address
	Receipt    core.Address // the reserve's aToken
}

// ErrUnknownReserve reports an asset outside the pinned allowlist.
var ErrUnknownReserve = errors.New("lending: reserve is not on the allowlist")

// Aave V3 Sepolia pool and reserves, read on chain on 2026-11-26 at block
// 12,218,918: each aToken's UNDERLYING_ASSET_ADDRESS() and POOL() match the
// entries below.
var sepoliaPool = address("0x6Ae43d3271ff6888e7Fc43Fd7321a503ff738951")

var sepoliaReserves = []Market{
	{Symbol: "USDC", Decimals: 6, Pool: sepoliaPool, Underlying: address("0x94a9D9AC8a22534E3FaCa9F4e7F2E2cf85d5E4C8"), Receipt: address("0x16dA4541aD1807f4443d92D26044C1147406EB80")},
	{Symbol: "WETH", Decimals: 18, Pool: sepoliaPool, Underlying: address("0xC558DBdd856501FCd9aaF1E62eae57A9F0629a3c"), Receipt: address("0x5b071b590a59395fE4025A0Ccc1FcC931AAc1830")},
	{Symbol: "LINK", Decimals: 18, Pool: sepoliaPool, Underlying: address("0xf8Fb3713D459D7C1018BD0A49D19b4C44290EBE5"), Receipt: address("0x3FfAf50D4F4E96eB78f2407c090b72e86eCaed24")},
}

// Reserves returns the allowlisted reserves of chain. Only Ethereum Sepolia has any.
func Reserves(chain core.ChainID) ([]Market, error) {
	if chain != core.Sepolia {
		return nil, errors.New("lending requires Ethereum Sepolia")
	}
	return append([]Market(nil), sepoliaReserves...), nil
}

// Reserve returns the allowlisted reserve for symbol on chain.
func Reserve(chain core.ChainID, symbol string) (Market, error) {
	all, err := Reserves(chain)
	if err != nil {
		return Market{}, err
	}
	for _, m := range all {
		if strings.EqualFold(m.Symbol, strings.TrimSpace(symbol)) {
			return m, nil
		}
	}
	return Market{}, ErrUnknownReserve
}

// Sepolia returns the USDC reserve, the first approved market.
func Sepolia(chain core.ChainID) (Market, error) { return Reserve(chain, "USDC") }

func address(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

// Build creates a zero-value call for one reserve. Supply and withdrawal always
// name the signer as beneficiary. The approval is limited to the reviewed
// amount and the pool.
//
//	approve(pool, amount)                          on the underlying token
//	supply(asset, amount, onBehalfOf=signer, 0)    on the pool
//	withdraw(asset, amount, to=signer)             on the pool
func Build(m Market, action string, signer core.Address, amount core.Units) (core.Address, []byte, error) {
	if !allowlisted(m) {
		return core.Address{}, nil, ErrUnknownReserve
	}
	n := amount.BigInt()
	if signer.IsZero() || amount.IsZero() || new(big.Int).Add(n, big.NewInt(1)).BitLen() > 256 {
		return core.Address{}, nil, errors.New("a signer and a finite positive amount are required")
	}
	target := m.Pool
	var data []byte
	switch action {
	case "approve":
		target = m.Underlying
		data = make([]byte, 68)
		copy(data, []byte{0x09, 0x5e, 0xa7, 0xb3})
		copy(data[16:36], m.Pool[:])
	case "supply", "withdraw":
		if action == "supply" {
			data = make([]byte, 132)
			copy(data, []byte{0x61, 0x7b, 0xa0, 0x37})
		} else {
			data = make([]byte, 100)
			copy(data, []byte{0x69, 0x32, 0x8d, 0xec})
		}
		copy(data[16:36], m.Underlying[:])
		copy(data[80:100], signer[:])
	default:
		return core.Address{}, nil, errors.New("unsupported lending action")
	}
	n.FillBytes(data[36:68])
	return target, data, nil
}

func allowlisted(m Market) bool {
	for _, r := range sepoliaReserves {
		if r == m {
			return true
		}
	}
	return false
}

// SupplyRoom returns the reserve's remaining supply capacity in base units.
// A nil result means the reserve has no supply cap; zero means it is full,
// frozen, paused, or inactive. Aave stores the whole-token cap in bits 116..151.
func (m Market) SupplyRoom(ctx context.Context, p interface {
	CallContract(context.Context, core.Address, []byte) ([]byte, error)
}) (*big.Int, error) {
	data := make([]byte, 36)
	copy(data, []byte{0xc4, 0x4b, 0x11, 0xf7})
	copy(data[16:], m.Underlying[:])
	config, err := p.CallContract(ctx, m.Pool, data)
	if err != nil {
		return nil, err
	}
	if len(config) != 32 {
		return nil, errors.New("invalid Aave reserve configuration")
	}
	bits := new(big.Int).SetBytes(config)
	if bits.Bit(56) == 0 || bits.Bit(57) != 0 || bits.Bit(60) != 0 {
		return new(big.Int), nil
	}
	cap := new(big.Int).Rsh(bits, 116)
	cap.And(cap, new(big.Int).SetUint64((1<<36)-1))
	if cap.Sign() == 0 {
		return nil, nil
	}
	supply, err := p.CallContract(ctx, m.Receipt, []byte{0x18, 0x16, 0x0d, 0xdd})
	if err != nil {
		return nil, err
	}
	if len(supply) != 32 {
		return nil, errors.New("invalid Aave receipt-token supply")
	}
	cap.Mul(cap, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(m.Decimals)), nil))
	cap.Sub(cap, new(big.Int).SetBytes(supply))
	if cap.Sign() < 0 {
		cap.SetUint64(0)
	}
	return cap, nil
}
