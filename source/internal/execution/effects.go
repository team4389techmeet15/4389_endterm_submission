package execution

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
)

// ErrNoExpectedEffects means a DeFi call or a batch came without the effects the user
// expects. The simulator reports effects but does not judge them, so without the caller's
// expectation nothing could check what a simulation shows.
var ErrNoExpectedEffects = errors.New("execution: a DeFi call needs the effects the user expects")

// ExpectedEffects is what the caller derived from the user's request for a DeFi call or a
// batch. Credits are the least amount of each token that the sender must gain. Debits are
// the most of each token that the sender may lose, and a token without a debit may not
// leave the sender at all. NativeDebit is the most native value that the sender may send,
// apart from gas, and NativeCredit the least native value that the sender must gain, such
// as the ether of a WETH withdrawal. A credit of stETH may fall short by at most 2 wei
// (sim.CheckCredits).
type ExpectedEffects struct {
	Credits      []sim.ExpectedCredit `json:",omitempty"`
	Debits       []TokenDebit         `json:",omitempty"`
	NativeDebit  *big.Int             `json:",omitempty"`
	NativeCredit *big.Int             `json:",omitempty"`
	// Views are read-only calls whose results after the calls must equal After, such as
	// owner() of a contract the calls deploy: code at an address that answers as expected.
	Views []ExpectedView `json:",omitempty"`
}

// ExpectedView is one read-only call and the exact result it must return after the calls.
type ExpectedView struct {
	Call  sim.ViewCall
	After []byte
}

// viewCalls lists the expected views as the simulator reads them.
func (e ExpectedEffects) viewCalls() []sim.ViewCall {
	var out []sim.ViewCall
	for _, v := range e.Views {
		out = append(out, v.Call)
	}
	return out
}

// TokenDebit is the most of one token that the sender may lose over a call or a batch.
type TokenDebit struct {
	Token  core.Address
	Amount *big.Int
}

// tokens lists the credit and debit tokens, which the simulation must read.
func (e ExpectedEffects) tokens() []core.Address {
	var out []core.Address
	for _, c := range e.Credits {
		out = append(out, c.Token)
	}
	for _, d := range e.Debits {
		out = append(out, d.Token)
	}
	return out
}

func (e ExpectedEffects) valid() bool {
	for _, c := range e.Credits {
		if c.Token.IsZero() || c.Amount == nil || c.Amount.Sign() <= 0 {
			return false
		}
	}
	for _, d := range e.Debits {
		if d.Token.IsZero() || d.Amount == nil || d.Amount.Sign() < 0 {
			return false
		}
	}
	for _, v := range e.Views {
		if v.Call.To.IsZero() || len(v.Call.Data) < 4 || len(v.After) == 0 {
			return false
		}
	}
	return (e.NativeDebit == nil || e.NativeDebit.Sign() >= 0) && (e.NativeCredit == nil || e.NativeCredit.Sign() > 0)
}

// steth is the stETH contract of the chain, whose credits may fall short by 2 wei, or zero.
func (c *Coordinator) steth() core.Address {
	if c.Protocols.Lido == nil {
		return core.Address{}
	}
	return c.Protocols.Lido.StETH
}

// checkDefiEffects compares a simulation of DeFi calls with what the user expects. Every
// credit must arrive. No token may leave the sender beyond its debit, by its balance or by
// its Transfer logs. Native value beyond NativeDebit may not leave, and value that leaves
// the sender goes only to a call's target. An approval of the sender is one the calls
// make, and each such allowance ends at zero. approved is aligned with the simulation's
// AllowancesAfter.
func checkDefiEffects(res sim.CallsResult, from core.Address, want ExpectedEffects, calls []chain.Payload, approved []sim.AllowanceQuery, steth core.Address) error {
	if err := sim.CheckCredits(res, from, want.Credits, steth); err != nil {
		return err
	}
	// Expected views lead the simulator's views, so ViewsAfter[i] answers want.Views[i]. A
	// simulator that read no views refuses rather than passes.
	if len(want.Views) > 0 && len(res.ViewsAfter) < len(want.Views) {
		return fmt.Errorf("%w: the simulator did not read the expected views", sim.ErrEffects)
	}
	for i, v := range want.Views {
		if !bytes.Equal(res.ViewsAfter[i], v.After) {
			return fmt.Errorf("%w: a view after the calls does not answer as expected", sim.ErrEffects)
		}
	}
	limits := map[core.Address]*big.Int{}
	for _, d := range want.Debits {
		limits[d.Token] = d.Amount
	}
	outflow := map[core.Address]*big.Int{}
	logged := map[core.Address]*big.Int{}
	for _, m := range res.TokenMoves {
		if m.Token == registry.EIP7708System || m.Amount == nil {
			continue
		}
		if logged[m.Token] == nil {
			logged[m.Token] = new(big.Int)
		}
		if m.From == from {
			logged[m.Token].Add(logged[m.Token], m.Amount)
		}
		if m.To == from {
			logged[m.Token].Sub(logged[m.Token], m.Amount)
		}
	}
	for token, out := range logged {
		outflow[token] = out
	}
	for token, delta := range res.TokenDelta[from] {
		if delta == nil {
			continue
		}
		if out := new(big.Int).Neg(delta); outflow[token] == nil || out.Cmp(outflow[token]) > 0 {
			outflow[token] = out
		}
	}
	for token, out := range outflow {
		limit := limits[token]
		if limit == nil {
			limit = new(big.Int)
		}
		if out.Cmp(limit) > 0 {
			return fmt.Errorf("%w: the sender loses more of token %s than expected", sim.ErrEffects, token.Checksum())
		}
	}
	nativeLimit := want.NativeDebit
	if nativeLimit == nil {
		nativeLimit = new(big.Int)
	}
	if d := res.NativeDelta[from]; d != nil && new(big.Int).Neg(d).Cmp(nativeLimit) > 0 {
		return fmt.Errorf("%w: the sender sends more native value than expected", sim.ErrEffects)
	}
	if want.NativeCredit != nil {
		if d := res.NativeDelta[from]; d == nil || d.Cmp(want.NativeCredit) < 0 {
			return fmt.Errorf("%w: the sender gains less native value than expected", sim.ErrEffects)
		}
	}
	targets := map[core.Address]bool{}
	for _, p := range calls {
		targets[p.To] = true
	}
	for _, m := range res.ValueMoves {
		if !m.Reverted && m.From == from && !targets[m.To] {
			return fmt.Errorf("%w: native value leaves the sender for an address outside the calls", sim.ErrEffects)
		}
	}
	pairs := map[[2]core.Address]bool{}
	for _, q := range approved {
		pairs[[2]core.Address{q.Token, q.Spender}] = true
	}
	for _, a := range res.Approvals {
		if a.Owner == from && !pairs[[2]core.Address{a.Token, a.Spender}] {
			return fmt.Errorf("%w: an approval the calls do not make", sim.ErrEffects)
		}
	}
	if len(res.AllowancesAfter) != len(approved) {
		return fmt.Errorf("%w: the allowances after the calls were not read", sim.ErrEffects)
	}
	for _, after := range res.AllowancesAfter {
		if after == nil || after.Sign() != 0 {
			return fmt.Errorf("%w: an approval of the calls stays open", sim.ErrEffects)
		}
	}
	return nil
}
