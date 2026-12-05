// Package staking describes Lido liquid staking on Ethereum Sepolia (DA-86
// Proposal) and builds its calls: stake ETH to
// stETH, exact approval for wrapping, wrap stETH to wstETH, unwrap wstETH.
// It does no I/O. Every other chain is refused.
package staking

import (
	"bytes"
	"errors"
	"math/big"

	"accesslayer/internal/core"
)

// Lido is the pinned Lido deployment on one chain.
type Lido struct {
	StETH  core.Address
	WstETH core.Address
}

// Actions this package builds.
const (
	ActionStake   = "submit"  // stETH.submit(0) with ETH value
	ActionApprove = "approve" // stETH.approve(wstETH, amount)
	ActionWrap    = "wrap"    // wstETH.wrap(amount)
	ActionUnwrap  = "unwrap"  // wstETH.unwrap(amount)
)

var (
	// ErrChain reports a chain other than Ethereum Sepolia.
	ErrChain = errors.New("staking runs on Ethereum Sepolia only")
	// ErrAction reports an unknown action or a bad amount or signer.
	ErrAction = errors.New("staking: unsupported action, amount, or signer")
)

// Addresses read on chain on 2026-11-26 at Sepolia block 12,219,039:
// wstETH.stETH() and WithdrawalQueue.STETH() both return this stETH.
var sepolia = Lido{
	StETH:  mustAddress("0x3e3FE7dBc6B4C189E7128855dD526361c49b40Af"),
	WstETH: mustAddress("0xB82381A3fBD3FaFA77B3a7bE693342618240067b"),
}

// Selectors and topics (checked with Foundry cast).
var (
	SelSubmit               = []byte{0xa1, 0x90, 0x3e, 0xab}
	SelApprove              = []byte{0x09, 0x5e, 0xa7, 0xb3}
	SelWrap                 = []byte{0xea, 0x59, 0x8c, 0xb0}
	SelUnwrap               = []byte{0xde, 0x0e, 0x9a, 0x3e}
	SelSharesOf             = []byte{0xf5, 0xeb, 0x42, 0xdc}
	SelGetSharesByPooledEth = []byte{0x19, 0x20, 0x84, 0x51}
	SelGetWstETHByStETH     = []byte{0xb0, 0xe3, 0x89, 0x00}
	SelGetStETHByWstETH     = []byte{0xbb, 0x29, 0x52, 0xfc}
	SelIsStakingPaused      = []byte{0x1e, 0xa7, 0xca, 0x89}
	SelGetCurrentStakeLimit = []byte{0x60, 0x9c, 0x4c, 0x6c}
	SelStETH                = []byte{0xc1, 0xfe, 0x3e, 0x48} // wstETH.stETH()

	TopicSubmitted = mustTopic("96a25c8ce0baabc1fdefd93e9ed25d8e092a3332f3aa9a41722b5697231d1d1a")
	TopicTransfer  = mustTopic("ddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef")
)

// Sepolia returns the pinned Lido deployment, or ErrChain.
func Sepolia(chain core.ChainID) (Lido, error) {
	if chain != core.Sepolia {
		return Lido{}, ErrChain
	}
	return sepolia, nil
}

// Call is one transaction the wallet signs.
type Call struct {
	To    core.Address
	Value *big.Int
	Data  []byte
}

// Build creates the call for action. Amounts are base units: wei for stake,
// stETH for approve and wrap, wstETH for unwrap.
func Build(chain core.ChainID, action string, signer core.Address, amount core.Units) (Call, error) {
	l, err := Sepolia(chain)
	if err != nil {
		return Call{}, err
	}
	n := amount.BigInt()
	if signer.IsZero() || n.Sign() <= 0 || n.BitLen() > 255 {
		return Call{}, ErrAction
	}
	word := func(b []byte) []byte { w := make([]byte, 32); copy(w[32-len(b):], b); return w }
	amountWord := n.FillBytes(make([]byte, 32))
	switch action {
	case ActionStake:
		// submit(address _referral) with no referral; the ETH value is the stake.
		return Call{To: l.StETH, Value: new(big.Int).Set(n), Data: append(append([]byte{}, SelSubmit...), word(nil)...)}, nil
	case ActionApprove:
		data := append(append([]byte{}, SelApprove...), word(l.WstETH[:])...)
		return Call{To: l.StETH, Value: new(big.Int), Data: append(data, amountWord...)}, nil
	case ActionWrap:
		return Call{To: l.WstETH, Value: new(big.Int), Data: append(append([]byte{}, SelWrap...), amountWord...)}, nil
	case ActionUnwrap:
		return Call{To: l.WstETH, Value: new(big.Int), Data: append(append([]byte{}, SelUnwrap...), amountWord...)}, nil
	}
	return Call{}, ErrAction
}

// Log is the part of a receipt log the checks read.
type Log struct {
	Address core.Address
	Topics  [][32]byte
	Data    []byte
}

// MatchesReceipt reports whether a successful receipt's logs show the
// reviewed action for owner:
//
//	submit: stETH Submitted(sender = owner, amount, referral = 0)
//	approve: stETH Approval(owner, wstETH, amount)
//	wrap:   wstETH Transfer(0 -> owner)
//	unwrap: wstETH Transfer(owner -> 0, amount)
func MatchesReceipt(l Lido, action string, owner core.Address, amount core.Units, logs []Log) bool {
	addr := func(t [32]byte) core.Address { var a core.Address; copy(a[:], t[12:]); return a }
	want := amount.BigInt()
	for _, g := range logs {
		if len(g.Topics) == 0 {
			continue
		}
		switch action {
		case ActionStake:
			if g.Address == l.StETH && g.Topics[0] == TopicSubmitted && len(g.Topics) == 2 && addr(g.Topics[1]) == owner &&
				len(g.Data) == 64 && new(big.Int).SetBytes(g.Data[:32]).Cmp(want) == 0 && allZero(g.Data[32:]) {
				return true
			}
		case ActionApprove:
			if g.Address == l.StETH && g.Topics[0] == topicApproval && len(g.Topics) == 3 && addr(g.Topics[1]) == owner &&
				addr(g.Topics[2]) == l.WstETH && len(g.Data) == 32 && new(big.Int).SetBytes(g.Data).Cmp(want) == 0 {
				return true
			}
		case ActionWrap:
			if g.Address == l.WstETH && g.Topics[0] == TopicTransfer && len(g.Topics) == 3 &&
				addr(g.Topics[1]).IsZero() && addr(g.Topics[2]) == owner && len(g.Data) == 32 && new(big.Int).SetBytes(g.Data).Sign() > 0 {
				return true
			}
		case ActionUnwrap:
			if g.Address == l.WstETH && g.Topics[0] == TopicTransfer && len(g.Topics) == 3 &&
				addr(g.Topics[1]) == owner && addr(g.Topics[2]).IsZero() && len(g.Data) == 32 && new(big.Int).SetBytes(g.Data).Cmp(want) == 0 {
				return true
			}
		}
	}
	return false
}

var topicApproval = mustTopic("8c5be1e5ebec7d5bd14f71427d1e84f3dd0314c0f7b2291e5b200ac8c7c3b925")

func allZero(b []byte) bool { return bytes.Count(b, []byte{0}) == len(b) }

func mustAddress(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

func mustTopic(h string) [32]byte {
	var t [32]byte
	for i := 0; i < 32; i++ {
		var b byte
		for _, c := range h[2*i : 2*i+2] {
			b <<= 4
			switch {
			case c >= '0' && c <= '9':
				b |= byte(c - '0')
			case c >= 'a' && c <= 'f':
				b |= byte(c-'a') + 10
			default:
				panic("staking: bad topic " + h)
			}
		}
		t[i] = b
	}
	return t
}
