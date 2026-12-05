package railgun

import (
	"bytes"
	"errors"
	"math/big"

	"accesslayer/internal/core"
)

// Calldata checks for the transactions the Railgun engine in the wallet bridge page asks
// the wallet to send (DA-52). Go decodes them independently before the user confirms.
// Selectors and layouts come from the RailgunSmartWallet V2.1 and RelayAdapt ABIs in
// @railgun-community/engine 9.9.1; the test vectors were encoded with ethers from those ABIs.

var (
	// SelectorShield is shield(((bytes32,(uint8,address,uint256),uint120),(bytes32[3],bytes32))[]).
	SelectorShield = [4]byte{0x04, 0x4a, 0x40, 0xc3}
	// SelectorTransact is RailgunSmartWallet.transact(Transaction[]).
	SelectorTransact = [4]byte{0xd8, 0xae, 0x13, 0x6a}
	// SelectorMulticall is RelayAdapt.multicall(bool,(address,bytes,uint256)[]).
	SelectorMulticall = [4]byte{0xe4, 0x89, 0x9c, 0x13}
	// SelectorApprove is ERC-20 approve(address,uint256).
	SelectorApprove = [4]byte{0x09, 0x5e, 0xa7, 0xb3}
)

// SepoliaWETH is the wrapped base token the engine shields ETH as on Sepolia
// (shared-models network-config.ts, checked 2026-11-27).
var SepoliaWETH = mustAddress("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14")

// ErrCalldata reports calldata that does not match the reviewed operation.
var ErrCalldata = errors.New("railgun: transaction does not match the request")

type abiWords []byte

func (w abiWords) word(i int) ([]byte, bool) {
	if i < 0 || (i+1)*32 > len(w) {
		return nil, false
	}
	return w[i*32 : (i+1)*32], true
}

func (w abiWords) uint(i int) (*big.Int, bool) {
	b, ok := w.word(i)
	if !ok {
		return nil, false
	}
	return new(big.Int).SetBytes(b), true
}

func (w abiWords) small(i int) (int, bool) {
	v, ok := w.uint(i)
	if !ok || !v.IsInt64() || v.Int64() < 0 || v.Int64() > int64(len(w)) {
		return 0, false
	}
	return int(v.Int64()), true
}

func (w abiWords) address(i int) (core.Address, bool) {
	b, ok := w.word(i)
	if !ok || !allZero(b[:12]) {
		return core.Address{}, false
	}
	return core.Address(b[12:]), true
}

// at returns the abiWords starting at byte offset off, which must be word aligned.
func (w abiWords) at(off int) (abiWords, bool) {
	if off < 0 || off%32 != 0 || off > len(w) {
		return nil, false
	}
	return w[off:], true
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func args(data []byte, sel [4]byte) (abiWords, bool) {
	if len(data) < 4 || !bytes.Equal(data[:4], sel[:]) || (len(data)-4)%32 != 0 {
		return nil, false
	}
	return abiWords(data[4:]), true
}

// ApproveCalldata is approve(spender, amount).
func ApproveCalldata(spender core.Address, amount core.Units) []byte {
	out := append([]byte{}, SelectorApprove[:]...)
	out = append(out, make([]byte, 12)...)
	out = append(out, spender[:]...)
	return append(out, amount.BigInt().FillBytes(make([]byte, 32))...)
}

// CheckShield checks shield calldata to the proxy: exactly one ERC-20 shield request of
// token for amount.
func CheckShield(data []byte, token core.Address, amount core.Units) error {
	w, ok := args(data, SelectorShield)
	if !ok {
		return ErrCalldata
	}
	off, ok1 := w.small(0)
	arr, ok2 := w.at(off)
	if !ok1 || !ok2 {
		return ErrCalldata
	}
	n, ok := arr.small(0)
	if !ok || n != 1 {
		return ErrCalldata
	}
	// ShieldRequest is static: npk, (tokenType, tokenAddress, tokenSubID), value,
	// encryptedBundle[3], shieldKey: 9 abiWords.
	item, ok := arr.at(32)
	if !ok || len(item) != 9*32 {
		return ErrCalldata
	}
	tokenType, ok1 := item.uint(1)
	addr, ok2 := item.address(2)
	subID, ok3 := item.uint(3)
	value, ok4 := item.uint(4)
	if !ok1 || !ok2 || !ok3 || !ok4 || tokenType.Sign() != 0 || subID.Sign() != 0 || addr != token || value.Cmp(amount.BigInt()) != 0 {
		return ErrCalldata
	}
	return nil
}

// CheckTransact checks transact calldata to the proxy for a private transfer: every
// transaction stays private (no unshield), targets chainID, and uses no adapt contract.
func CheckTransact(data []byte, chainID core.ChainID) error {
	w, ok := args(data, SelectorTransact)
	if !ok {
		return ErrCalldata
	}
	off, ok1 := w.small(0)
	arr, ok2 := w.at(off)
	if !ok1 || !ok2 {
		return ErrCalldata
	}
	n, ok := arr.small(0)
	if !ok || n < 1 || n > 10 {
		return ErrCalldata
	}
	elems := arr[32:]
	for i := 0; i < n; i++ {
		toff, ok1 := elems.small(i)
		tx, ok2 := elems.at(toff)
		if !ok1 || !ok2 {
			return ErrCalldata
		}
		// Transaction head: proof (8 abiWords), merkleRoot, nullifiers offset, commitments
		// offset, boundParams offset, unshieldPreimage (5 abiWords).
		boff, ok1 := tx.small(11)
		bp, ok2 := tx.at(boff)
		if !ok1 || !ok2 {
			return ErrCalldata
		}
		unshield, ok1 := bp.uint(2)
		chain, ok2 := bp.uint(3)
		adapt, ok3 := bp.address(4)
		if !ok1 || !ok2 || !ok3 || unshield.Sign() != 0 || !chain.IsUint64() || chain.Uint64() != uint64(chainID) || !adapt.IsZero() {
			return ErrCalldata
		}
		// The unshield preimage must be empty: abiWords 12 to 16.
		for j := 12; j <= 16; j++ {
			b, ok := tx.word(j)
			if !ok || !allZero(b) {
				return ErrCalldata
			}
		}
	}
	return nil
}

// SelectorWrapBase is RelayAdapt.wrapBase(uint256).
var SelectorWrapBase = [4]byte{0xe9, 0xa0, 0x59, 0xa3}

// CheckShieldBase checks a base-token shield sent to relayAdapt with value ETH. It must
// be multicall(true, [wrapBase(amount), shield([WETH for amount])]), both calls to
// relayAdapt with zero value, as RelayAdaptV2Contract.populateShieldBaseToken builds it.
func CheckShieldBase(data []byte, value, amount core.Units, relayAdapt core.Address) error {
	w, ok := args(data, SelectorMulticall)
	if !ok || value.Cmp(amount) != 0 {
		return ErrCalldata
	}
	requireSuccess, ok1 := w.uint(0)
	off, ok2 := w.small(1)
	arr, ok3 := w.at(off)
	if !ok1 || !ok2 || !ok3 || requireSuccess.Cmp(big.NewInt(1)) != 0 {
		return ErrCalldata
	}
	n, ok := arr.small(0)
	if !ok || n != 2 {
		return ErrCalldata
	}
	elems := arr[32:]
	var calls [2][]byte
	for i := 0; i < 2; i++ {
		coff, ok1 := elems.small(i)
		call, ok2 := elems.at(coff)
		if !ok1 || !ok2 {
			return ErrCalldata
		}
		to, ok1 := call.address(0)
		doff, ok2 := call.small(1)
		v, ok3 := call.uint(2)
		raw, ok4 := call.at(doff)
		if !ok1 || !ok2 || !ok3 || !ok4 || to != relayAdapt || v.Sign() != 0 {
			return ErrCalldata
		}
		length, ok := raw.small(0)
		if !ok || 32+length > len(raw) {
			return ErrCalldata
		}
		calls[i] = raw[32 : 32+length]
	}
	wrap := append(append([]byte{}, SelectorWrapBase[:]...), amount.BigInt().FillBytes(make([]byte, 32))...)
	if !bytes.Equal(calls[0], wrap) {
		return ErrCalldata
	}
	return CheckShield(calls[1], SepoliaWETH, amount)
}
