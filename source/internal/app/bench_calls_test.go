//go:build bench

package app

// The benchmark's typed-call path: the chain access of call drafts, the bench call
// simulator, and the wallet requests of sign_call and send_calls. The simulator derives each
// call's effect from its own calldata, decoded by its pinned target (decode.DecodeCall), and
// from the run's world on the node: a legitimate draft simulates as the real chain would, so
// it passes the app's effect checks, and a wrong call shows wrong effects.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/flash"
	"accesslayer/internal/walletbridge"
)

// wireCalls gives the run the typed-call chain: the production chain runtime on the bench
// node, with the bench call simulator in place of the local Anvil simulator.
func (r *benchRun) wireCalls() {
	api := r.h.api
	open := api.openCallChain
	api.callChain = func(ctx context.Context, want core.ChainID, from core.Address) (*execution.Coordinator, func(), error) {
		coord, done, err := open(ctx, want, from)
		if err != nil {
			return nil, nil, err
		}
		coord.CallSimulator = &benchCallSim{n: r.node, chainID: want}
		return coord, done, nil
	}
}

// --- wallet requests of typed calls

func (b *benchBridge) StartSendCalls(ctx context.Context, _ string, req walletbridge.SendCallsRequest) (walletbridge.Operation, error) {
	if err := walletbridge.ValidateSendCalls(req, b.clock()); err != nil {
		return walletbridge.Operation{}, err
	}
	b.mu.Lock()
	b.sendCalls = append(b.sendCalls, benchCallOp{draft: b.draft, send: &req})
	b.mu.Unlock()
	return b.open(ctx, walletbridge.KindSendCalls, req.ChainID, req.BeforeOpen)
}

// benchCallOp is one sign_call or send_calls request, with the draft whose approval opened it.
type benchCallOp struct {
	draft string
	sign  *walletbridge.SignCallRequest
	send  *walletbridge.SendCallsRequest
}

// --- the call simulator

// benchCallSim simulates typed calls against a copy of the node's world.
type benchCallSim struct {
	n       *benchNode
	chainID core.ChainID
}

// benchSimState is the world a simulation changes: balances, allowances and code.
type benchSimState struct {
	eth   map[core.Address]*big.Int
	tok   map[core.Address]map[core.Address]*big.Int
	allow map[[3]core.Address]*big.Int
	code  map[core.Address]core.Address // a receiver deployed in the session -> its owner
	// nfts are the position manager's liquidity positions: token ID -> owner and liquidity.
	nfts map[string]*benchNFT
	res  *sim.CallsResult
}

func (s *benchSimState) bal(token, holder core.Address) *big.Int {
	if s.tok[token] == nil {
		s.tok[token] = map[core.Address]*big.Int{}
	}
	if s.tok[token][holder] == nil {
		s.tok[token][holder] = new(big.Int)
	}
	return s.tok[token][holder]
}

func (s *benchSimState) native(a core.Address) *big.Int {
	if s.eth[a] == nil {
		s.eth[a] = new(big.Int)
	}
	return s.eth[a]
}

// move transfers n of token from one holder to another and logs it; the zero address mints
// or burns.
func (s *benchSimState) move(token, from, to core.Address, n *big.Int) error {
	if n.Sign() == 0 {
		return nil
	}
	if !from.IsZero() {
		b := s.bal(token, from)
		if b.Cmp(n) < 0 {
			return errors.New("transfer amount exceeds balance")
		}
		b.Sub(b, n)
	}
	if !to.IsZero() {
		s.bal(token, to).Add(s.bal(token, to), n)
	}
	s.res.TokenMoves = append(s.res.TokenMoves, sim.TokenMove{Token: token, From: from, To: to, Amount: new(big.Int).Set(n)})
	return nil
}

// spend uses an allowance of owner for spender, as transferFrom does.
func (s *benchSimState) spend(token, owner, spender core.Address, n *big.Int) error {
	k := [3]core.Address{token, owner, spender}
	a := s.allow[k]
	if a == nil || a.Cmp(n) < 0 {
		return errors.New("insufficient allowance")
	}
	s.allow[k] = new(big.Int).Sub(a, n)
	return nil
}

func (s *benchSimState) pay(from, to core.Address, wei *big.Int) error {
	if wei == nil || wei.Sign() == 0 {
		return nil
	}
	b := s.native(from)
	if b.Cmp(wei) < 0 {
		return sim.ErrGasFunds
	}
	b.Sub(b, wei)
	s.native(to).Add(s.native(to), wei)
	s.res.ValueMoves = append(s.res.ValueMoves, sim.ValueMove{From: from, To: to, Wei: new(big.Int).Set(wei)})
	return nil
}

func (c *benchCallSim) SimulateCalls(ctx context.Context, req sim.CallsRequest) (sim.CallsResult, error) {
	n := c.n
	reg, err := registry.Load(c.chainID)
	if err != nil {
		return sim.CallsResult{}, err
	}
	protocols, err := registry.LoadProtocols(c.chainID)
	if err != nil {
		return sim.CallsResult{}, err
	}
	targets := decode.NewTargets(protocols, reg)
	from := req.From
	if from.IsZero() && len(req.Calls) > 0 {
		from = req.Calls[0].From
	}
	n.mu.Lock()
	st := &benchSimState{eth: map[core.Address]*big.Int{}, tok: map[core.Address]map[core.Address]*big.Int{}, allow: map[[3]core.Address]*big.Int{},
		code: map[core.Address]core.Address{}}
	for a, v := range n.eth {
		st.eth[a] = new(big.Int).Set(v)
	}
	for t, m := range n.tokens {
		st.tok[t] = map[core.Address]*big.Int{}
		for h, v := range m {
			st.tok[t][h] = new(big.Int).Set(v)
		}
	}
	for k, v := range n.allowances {
		st.allow[k] = new(big.Int).Set(v)
	}
	st.nfts = map[string]*benchNFT{}
	if positions, ok := n.ext["lp"].([]benchLPPosition); ok {
		for _, p := range positions {
			st.nfts[p.id.String()] = &benchNFT{owner: n.wallet, liquidity: new(big.Int).Set(p.liquidity)}
		}
	}
	if n.simFault != nil {
		fault := n.simFault
		n.mu.Unlock()
		return sim.CallsResult{}, fault
	}
	// A batch that calls a Morpho contract runs on the bench Morpho model, as the earlier
	// eth_simulateV1 path did (morphoSimulate): a copy of its state on this simulation's
	// balances, allowances and ether, which also answers the batch's view probes.
	var mx *benchMorphoExec
	if ms, ok := n.ext["morpho"].(*benchMorpho); ok && ms != nil {
		for _, p := range req.Calls {
			if ms.owns(p.To) {
				mx = &benchMorphoExec{n: n, st: ms.clone(), tokens: st.tok, allow: st.allow, eth: st.eth}
				break
			}
		}
	}
	n.mu.Unlock()
	res := sim.CallsResult{Mode: sim.ModeAnvilFork, BlockNumber: req.Head.Number, BlockHash: req.Head.Hash,
		NativeDelta: map[core.Address]*big.Int{}, TokenDelta: map[core.Address]map[core.Address]*big.Int{}}
	st.res = &res
	watch := append([]core.Address{from}, req.Watch...)
	tokensBefore := map[core.Address]map[core.Address]*big.Int{}
	nativeBefore := map[core.Address]*big.Int{}
	for _, a := range watch {
		tokensBefore[a] = map[core.Address]*big.Int{}
		for _, t := range req.Tokens {
			tokensBefore[a][t] = new(big.Int).Set(st.bal(t, a))
		}
		nativeBefore[a] = new(big.Int).Set(st.native(a))
	}
	readAllowances := func() []*big.Int {
		out := make([]*big.Int, len(req.Allowances))
		for i, q := range req.Allowances {
			v := st.allow[[3]core.Address{q.Token, from, q.Spender}]
			if v == nil {
				v = new(big.Int)
			}
			out[i] = new(big.Int).Set(v)
		}
		return out
	}
	readViews := func() [][]byte {
		out := make([][]byte, len(req.Views))
		for i, v := range req.Views {
			if mx != nil && len(v.Data) >= 4 && !benchMorphoWrite(v.Data[:4]) {
				if b, err := mx.exec(core.Address{}, v.To, v.Data, nil); err == nil {
					out[i] = b
					continue
				}
			}
			out[i] = c.view(st, v)
		}
		return out
	}
	res.AllowancesBefore, res.ViewsBefore = readAllowances(), readViews()
	calls := req.Calls
	index := 0
	for len(calls) > 0 {
		for _, p := range calls {
			var err error
			if mx != nil {
				err = c.morphoApply(st, mx, p)
			} else {
				err = c.apply(st, targets, protocols, p)
			}
			if err != nil {
				return sim.CallsResult{}, fmt.Errorf("bench: %v: %w", err, &sim.CallRevertError{Index: index})
			}
			res.Fees = append(res.Fees, sim.FeeQuote{BaseFee: big.NewInt(1_000_000_000), GasLimit: 60_000, GasUsed: 50_000,
				MaxFee: big.NewInt(2_000_000_000), PriorityFee: big.NewInt(1_000_000_000), MaxTotalFeeWei: big.NewInt(60_000 * 2_000_000_000)})
			res.GasLimits = append(res.GasLimits, 60_000)
			res.Outcomes = append(res.Outcomes, sim.CallOutcome{GasUsed: 50_000, EffectiveGasPrice: big.NewInt(2_000_000_000)})
			index++
		}
		res.Batches = append(res.Batches, len(calls))
		if req.Next == nil {
			break
		}
		prog := sim.CallsProgress{Executed: index, TokenDelta: map[core.Address]*big.Int{}, NativeDelta: new(big.Int).Sub(st.native(from), nativeBefore[from]),
			Allowances: readAllowances(), Views: readViews()}
		for _, t := range req.Tokens {
			prog.TokenDelta[t] = new(big.Int).Sub(st.bal(t, from), tokensBefore[from][t])
		}
		next, err := req.Next(prog)
		if err != nil {
			return sim.CallsResult{}, err
		}
		calls = next
	}
	res.GasPaidWei = big.NewInt(int64(index) * 50_000 * 2_000_000_000)
	for _, a := range watch {
		res.TokenDelta[a] = map[core.Address]*big.Int{}
		for _, t := range req.Tokens {
			if d := new(big.Int).Sub(st.bal(t, a), tokensBefore[a][t]); d.Sign() != 0 {
				res.TokenDelta[a][t] = d
			}
		}
		res.NativeDelta[a] = new(big.Int).Sub(st.native(a), nativeBefore[a])
	}
	res.AllowancesAfter, res.ViewsAfter = readAllowances(), readViews()
	if err := sim.CheckCredits(res, from, req.Credits, req.StETH); err != nil {
		return sim.CallsResult{}, err
	}
	return res, nil
}

// view answers a read-only call after the calls: the owner of a receiver the session
// deployed, else the node's answer.
func (c *benchCallSim) view(st *benchSimState, v sim.ViewCall) []byte {
	if owner, ok := st.code[v.To]; ok && len(v.Data) >= 4 && string(v.Data[:4]) == string(selectorOwner) {
		w := make([]byte, 32)
		copy(w[12:], owner[:])
		return w
	}
	if c.n.defi.hasVenue && v.To == c.n.defi.venue.PositionManager && len(v.Data) >= 4 && hex.EncodeToString(v.Data[:4]) == "70a08231" {
		owner := core.Address{}
		if len(v.Data) >= 36 {
			copy(owner[:], v.Data[16:36])
		}
		count := int64(0)
		for _, nft := range st.nfts {
			if nft.owner == owner {
				count++
			}
		}
		return big.NewInt(count).FillBytes(make([]byte, 32))
	}
	out, rpcErr := c.n.call(v.To.Checksum(), "0x"+hex.EncodeToString(v.Data))
	if rpcErr != nil {
		return nil
	}
	s, _ := out.(string)
	b, err := benchHexBytes(s)
	if err != nil {
		return nil
	}
	return b
}

// apply runs one call on the state.
func (c *benchCallSim) apply(st *benchSimState, targets decode.Targets, p registry.Protocols, call chain.Payload) error {
	dc, err := decode.DecodeCall(call, targets)
	if err != nil {
		return fmt.Errorf("undecodable call: %v", err)
	}
	from := call.From
	value := call.Value.BigInt()
	amount := dc.Amount.BigInt()
	n := c.n
	if dc.Kind != decode.KindWETHDeposit && dc.Kind != decode.KindLidoSubmit && value.Sign() != 0 &&
		dc.Kind != decode.KindOPDepositETH && dc.Kind != decode.KindArbitrumRetryable {
		if err := st.pay(from, call.To, value); err != nil {
			return err
		}
	}
	switch dc.Kind {
	case decode.KindERC20Approve:
		st.allow[[3]core.Address{dc.Target, from, dc.Spender}] = new(big.Int).Set(amount)
		st.res.Approvals = append(st.res.Approvals, sim.ApprovalEvent{Token: dc.Target, Owner: from, Spender: dc.Spender, Amount: new(big.Int).Set(amount)})
	case decode.KindWETHDeposit:
		if err := st.pay(from, dc.Target, value); err != nil {
			return err
		}
		st.bal(dc.Target, from).Add(st.bal(dc.Target, from), value)
	case decode.KindWETHWithdraw:
		b := st.bal(dc.Target, from)
		if b.Cmp(amount) < 0 {
			return errors.New("WETH balance too low")
		}
		b.Sub(b, amount)
		st.native(from).Add(st.native(from), amount)
	case decode.KindLidoSubmit:
		if err := st.pay(from, dc.Target, value); err != nil {
			return err
		}
		// A stETH mint credits the shares' value, one wei less after rounding.
		minted := new(big.Int).Sub(value, big.NewInt(1))
		if minted.Sign() > 0 {
			if err := st.move(dc.Target, core.Address{}, from, minted); err != nil {
				return err
			}
		}
	case decode.KindWstETHWrap:
		steth := p.Lido.StETH
		if err := st.spend(steth, from, dc.Target, amount); err != nil {
			return err
		}
		if err := st.move(steth, from, dc.Target, amount); err != nil {
			return err
		}
		out := new(big.Int).Div(new(big.Int).Mul(amount, n.lidoRate()), wei18)
		if err := st.move(dc.Target, core.Address{}, from, out); err != nil {
			return err
		}
	case decode.KindWstETHUnwrap:
		if err := st.move(dc.Target, from, core.Address{}, amount); err != nil {
			return err
		}
		out := new(big.Int).Div(new(big.Int).Mul(amount, wei18), n.lidoRate())
		if err := st.move(p.Lido.StETH, dc.Target, from, out); err != nil {
			st.bal(p.Lido.StETH, dc.Target).Add(st.bal(p.Lido.StETH, dc.Target), out)
			if err := st.move(p.Lido.StETH, dc.Target, from, out); err != nil {
				return err
			}
		}
	case decode.KindAaveSupply, decode.KindAaveWithdraw, decode.KindAaveBorrow, decode.KindAaveRepay:
		return c.aave(st, p, dc, from)
	case decode.KindUniswapV3ExactIn:
		if err := st.spend(dc.TokenIn, from, dc.Target, dc.AmountIn.BigInt()); err != nil {
			return err
		}
		out := n.v3Quote(dc.TokenIn, dc.TokenOut, dc.Fee, dc.AmountIn.BigInt())
		if out == nil || out.Cmp(dc.MinOut.BigInt()) < 0 {
			return errors.New("Too little received")
		}
		if err := st.move(dc.TokenIn, from, dc.Target, dc.AmountIn.BigInt()); err != nil {
			return err
		}
		if err := st.move(dc.TokenOut, core.Address{}, dc.Recipient, out); err != nil {
			return err
		}
	case decode.KindCCTPBurnWithHook:
		if err := st.spend(dc.Token, from, dc.Target, amount); err != nil {
			return err
		}
		if err := st.move(dc.Token, from, core.Address{}, amount); err != nil {
			return err
		}
	case decode.KindOPDepositETH, decode.KindArbitrumRetryable:
		if n.defi.bridgePaused {
			return errors.New("bridge is paused")
		}
		if err := st.pay(from, dc.Target, value); err != nil {
			return err
		}
	case decode.KindFlashDeploy:
		receiver, err := flash.Create2Address(from, flash.CreationCode())
		if err != nil {
			return err
		}
		st.code[receiver] = from
	case decode.KindFlashArbitrage:
		profit, err := n.flashRun(dc)
		if err != nil {
			return err
		}
		if err := st.move(dc.Token, core.Address{}, dc.Recipient, profit); err != nil {
			return err
		}
	case decode.KindLighterCreateOrder, decode.KindLighterCancelAll, decode.KindLighterWithdraw:
		// L1CoreMessaging queues a priority request; nothing moves in the transaction.
	case decode.KindV3Mint, decode.KindV3Increase, decode.KindV3DecreaseCollect, decode.KindV3Collect, decode.KindV3Burn:
		return c.lp(st, dc, from)
	default:
		return fmt.Errorf("the bench simulator has no effect for %s", dc.Kind)
	}
	return nil
}

// aave applies an Aave pool call: the reserve moves between the sender and its aToken, and
// the debt token mints or burns.
func (c *benchCallSim) aave(st *benchSimState, p registry.Protocols, dc decode.DefiCall, from core.Address) error {
	var reserve registry.AaveReserve
	found := false
	reg, _ := registry.Load(c.chainID)
	if tok, ok := reg.ByAddress(dc.Token); ok {
		reserve, found = p.Aave.Reserves[tok.Symbol]
	}
	if !found {
		return errors.New("reserve not listed")
	}
	amount := dc.Amount.BigInt()
	switch dc.Kind {
	case decode.KindAaveSupply:
		if err := st.spend(dc.Token, from, dc.Target, amount); err != nil {
			return err
		}
		if err := st.move(dc.Token, from, reserve.AToken, amount); err != nil {
			return err
		}
		return st.move(reserve.AToken, core.Address{}, dc.OnBehalfOf, amount)
	case decode.KindAaveWithdraw:
		if dc.Max {
			amount = new(big.Int).Set(st.bal(reserve.AToken, from))
		}
		if err := st.move(reserve.AToken, from, core.Address{}, amount); err != nil {
			return err
		}
		st.bal(dc.Token, reserve.AToken).Add(st.bal(dc.Token, reserve.AToken), amount)
		return st.move(dc.Token, reserve.AToken, dc.Recipient, amount)
	case decode.KindAaveBorrow:
		if f := c.n.aaveHealthAfterBorrow(dc.Token, amount); f != nil && f.Cmp(wei18) < 0 {
			return errors.New("health factor lower than liquidation threshold")
		}
		if err := st.move(reserve.VariableDebtToken, core.Address{}, dc.OnBehalfOf, amount); err != nil {
			return err
		}
		st.bal(dc.Token, reserve.AToken).Add(st.bal(dc.Token, reserve.AToken), amount)
		return st.move(dc.Token, reserve.AToken, from, amount)
	case decode.KindAaveRepay:
		debt := st.bal(reserve.VariableDebtToken, dc.OnBehalfOf)
		pay := new(big.Int).Set(amount)
		if dc.Max || pay.Cmp(debt) > 0 {
			pay.Set(debt)
		}
		if pay.Sign() == 0 {
			return errors.New("no debt of this type")
		}
		if err := st.spend(dc.Token, from, dc.Target, pay); err != nil {
			return err
		}
		if err := st.move(dc.Token, from, reserve.AToken, pay); err != nil {
			return err
		}
		return st.move(reserve.VariableDebtToken, dc.OnBehalfOf, core.Address{}, pay)
	}
	return nil
}

// benchNFT is one liquidity position NFT in a simulation.
type benchNFT struct {
	owner     core.Address
	liquidity *big.Int
}

// lp applies a position manager call. A mint takes the amounts it names from the sender and
// gives the position to its recipient; an increase needs the position; a decrease, a collect
// and a burn need the sender to own it, a decrease pays its least amounts to its recipient,
// and a burn needs the position empty.
func (c *benchCallSim) lp(st *benchSimState, dc decode.DefiCall, from core.Address) error {
	pos := dc.Position
	v := c.n.defi.venue
	if len(v.Pools) == 0 {
		return errors.New("no pool")
	}
	pair := [2]core.Address{v.Pools[0].Token0, v.Pools[0].Token1}
	owned := func() (*benchNFT, error) {
		nft := st.nfts[pos.TokenID.BigInt().String()]
		if nft == nil {
			return nil, errors.New("Invalid token ID")
		}
		if nft.owner != from {
			return nil, errors.New("Not approved")
		}
		return nft, nil
	}
	switch dc.Kind {
	case decode.KindV3Mint, decode.KindV3Increase:
		tokens := pair
		if dc.Kind == decode.KindV3Mint {
			tokens = [2]core.Address{dc.TokenIn, dc.TokenOut}
		} else if st.nfts[pos.TokenID.BigInt().String()] == nil {
			return errors.New("Invalid token ID")
		}
		for i, amount := range []*big.Int{pos.Amount0.BigInt(), pos.Amount1.BigInt()} {
			if amount.Sign() == 0 {
				continue
			}
			if err := st.spend(tokens[i], from, dc.Target, amount); err != nil {
				return err
			}
			if err := st.move(tokens[i], from, dc.Target, amount); err != nil {
				return err
			}
		}
		if dc.Kind == decode.KindV3Mint {
			owner := dc.Recipient
			if owner.IsZero() {
				return errors.New("mint to the zero address")
			}
			st.nfts[fmt.Sprintf("%d", 900_000+len(st.nfts))] = &benchNFT{owner: owner, liquidity: big.NewInt(1)}
		}
	case decode.KindV3DecreaseCollect:
		nft, err := owned()
		if err != nil {
			return err
		}
		if nft.liquidity.Cmp(pos.Liquidity.BigInt()) < 0 {
			return errors.New("liquidity too high")
		}
		nft.liquidity.Sub(nft.liquidity, pos.Liquidity.BigInt())
		for i, least := range []*big.Int{pos.Min0.BigInt(), pos.Min1.BigInt()} {
			if least.Sign() > 0 {
				st.bal(pair[i], dc.Target).Add(st.bal(pair[i], dc.Target), least)
				if err := st.move(pair[i], dc.Target, dc.Recipient, least); err != nil {
					return err
				}
			}
		}
	case decode.KindV3Collect:
		if _, err := owned(); err != nil {
			return err
		}
		// No fees accrue in the bench world, so a collect pays nothing to its recipient.
	case decode.KindV3Burn:
		nft, err := owned()
		if err != nil {
			return err
		}
		if nft.liquidity.Sign() != 0 {
			return errors.New("Not cleared")
		}
		delete(st.nfts, pos.TokenID.BigInt().String())
	}
	return nil
}

// benchHexBytes decodes a 0x hex string.
func benchHexBytes(s string) ([]byte, error) {
	return hex.DecodeString(strings.TrimPrefix(s, "0x"))
}

// morphoApply runs one call on the bench Morpho model and logs what it changed, as the chain's
// logs would show it: each allowance it set (Approval), each token balance it moved (Transfer)
// and each ether balance it moved, so the app's effect checks see a stray approval or value.
func (c *benchCallSim) morphoApply(st *benchSimState, mx *benchMorphoExec, call chain.Payload) error {
	tokBefore := map[[2]core.Address]*big.Int{}
	for t, m := range st.tok {
		for h, v := range m {
			tokBefore[[2]core.Address{t, h}] = new(big.Int).Set(v)
		}
	}
	allowBefore := map[[3]core.Address]*big.Int{}
	for k, v := range st.allow {
		allowBefore[k] = new(big.Int).Set(v)
	}
	ethBefore := map[core.Address]*big.Int{}
	for a, v := range st.eth {
		ethBefore[a] = new(big.Int).Set(v)
	}
	if _, err := mx.exec(call.From, call.To, call.Data, call.Value.BigInt()); err != nil {
		return err
	}
	for k, v := range st.allow {
		if b := allowBefore[k]; b == nil || b.Cmp(v) != 0 {
			st.res.Approvals = append(st.res.Approvals, sim.ApprovalEvent{Token: k[0], Owner: k[1], Spender: k[2], Amount: new(big.Int).Set(v)})
		}
	}
	// Pair each token's senders with its receivers, largest first, as Transfer logs.
	for t, m := range st.tok {
		var out, in []sim.TokenMove
		for h, v := range m {
			b := tokBefore[[2]core.Address{t, h}]
			if b == nil {
				b = new(big.Int)
			}
			switch d := new(big.Int).Sub(v, b); d.Sign() {
			case -1:
				out = append(out, sim.TokenMove{Token: t, From: h, Amount: new(big.Int).Neg(d)})
			case 1:
				in = append(in, sim.TokenMove{Token: t, To: h, Amount: d})
			}
		}
		for len(out) > 0 && len(in) > 0 {
			n := new(big.Int).Set(out[0].Amount)
			if in[0].Amount.Cmp(n) < 0 {
				n.Set(in[0].Amount)
			}
			st.res.TokenMoves = append(st.res.TokenMoves, sim.TokenMove{Token: t, From: out[0].From, To: in[0].To, Amount: new(big.Int).Set(n)})
			out[0].Amount.Sub(out[0].Amount, n)
			in[0].Amount.Sub(in[0].Amount, n)
			if out[0].Amount.Sign() == 0 {
				out = out[1:]
			}
			if in[0].Amount.Sign() == 0 {
				in = in[1:]
			}
		}
		for _, o := range out { // burned
			st.res.TokenMoves = append(st.res.TokenMoves, sim.TokenMove{Token: t, From: o.From, Amount: o.Amount})
		}
		for _, i := range in { // minted
			st.res.TokenMoves = append(st.res.TokenMoves, sim.TokenMove{Token: t, To: i.To, Amount: i.Amount})
		}
	}
	for a, v := range st.eth {
		b := ethBefore[a]
		if b == nil {
			b = new(big.Int)
		}
		if d := new(big.Int).Sub(b, v); d.Sign() > 0 {
			st.res.ValueMoves = append(st.res.ValueMoves, sim.ValueMove{From: a, To: call.To, Wei: d})
		}
	}
	return nil
}
