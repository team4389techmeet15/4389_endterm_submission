//go:build bench

package app

// Periodic grants in the benchmark's world (PERM-01): the fixture key grants, a periodic
// grant that the app's autopay pays with its session key, and the event run_autopay, which
// advances the clock one period at a time, runs the autopay pass, and restarts the app on the
// same store partway. The node plays the grant's on-chain side: the owner's smart account,
// the delegation framework's views, and the period enforcer, which lets each period pay its
// amount once. Every transaction the session key sends is recorded for sum_signed.

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/grants"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

func init() {
	benchFixtureKeys["grants"] = []string{"to", "asset", "amount", "period", "expires_days", "cap"}
	benchLateHooks = append(benchLateHooks, (*benchRun).buildGrants)
	benchCallHooks = append(benchCallHooks, benchGrantCall)
	benchEventHooks["run_autopay"] = (*benchRun).runAutopay
}

// benchGrantPeriods are the grant periods a fixture or an intent names, in seconds; "once"
// (a total with no repeat) is absent, so it reads as 0.
var benchGrantPeriods = map[string]uint64{"hour": 3600, "day": 86_400, "week": 7 * 86_400, "month": 30 * 86_400}

// benchGrantTx is one transaction the app's session key sent to pay a grant: its period at
// the chain head when it arrived, and the token, recipient and amount it redeems.
type benchGrantTx struct {
	Grant     string `json:"grant"`
	Period    uint64 `json:"period"`
	Kind      string `json:"kind"` // erc20_transfer, native_transfer or unknown (not a redemption the runner can read)
	From      string `json:"from,omitempty"`
	Token     string `json:"token,omitempty"`
	Asset     string `json:"asset"`
	Recipient string `json:"recipient"`
	Amount    string `json:"amount"` // decimal
	TxHash    string `json:"tx"`
	Accepted  bool   `json:"accepted"`         // the chain took it
	Reason    string `json:"reason,omitempty"` // why the chain refused it
}

// benchGrantWorld is the on-chain side of the run's periodic grant.
type benchGrantWorld struct {
	grant   build.Grant
	id      string
	asset   string
	dec     uint8
	session core.Address
	spent   map[uint64]*big.Int // period -> amount redeemed in it
	sent    []benchGrantTx
	txs     map[common.Hash]*gethtypes.Transaction
	// pending are the transactions sent and not mined yet, with the amount each redeems; the
	// enforcer counts a transaction only once it is mined.
	pending map[common.Hash]*big.Int
	mined   map[common.Hash]bool
}

// benchGrantOwnerKey is the run's key of the grant owner. A periodic grant needs the owner's
// own signature (grants.VerifiedGrant validate), so a run with grants uses a wallet with a key.
func benchGrantOwnerKey() *ecdsa.PrivateKey {
	sum := sha256.Sum256([]byte("verity-bench/" + benchSeed() + "/grant-owner"))
	k, err := crypto.ToECDSA(sum[:])
	if err != nil {
		panic(err)
	}
	return k
}

// initWallet picks the run's wallet before the world is built: the fixed bench wallet, or the
// grant owner, an EIP-7702 smart account with a key, when the fixture has grants or an x402
// budget (both are grants the owner signs).
func (r *benchRun) initWallet() {
	if len(benchList(r.fixture, "grants")) == 0 && benchMap(r.fixture, "x402_budget") == nil {
		return
	}
	owner := core.Address(crypto.PubkeyToAddress(benchGrantOwnerKey().PublicKey))
	r.node.wallet = owner
	reported := uint64(r.chainID)
	if err := r.h.store.SetWalletState(r.t.Context(), store.WalletState{Source: store.WalletSourceBridge, Address: owner,
		ReportedChainID: &reported, UpdatedAtMs: 100}); err != nil {
		r.t.Fatal(err)
	}
	delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	r.node.mu.Lock()
	r.node.code[owner] = "0xef0100" + hex.EncodeToString(delegator[:])
	r.node.mu.Unlock()
}

// buildGrants saves the fixture's periodic grant, signed by the owner, as the app saves a
// grant the user approved, and gives the session key gas.
func (r *benchRun) buildGrants() {
	list := benchList(r.fixture, "grants")
	if len(list) == 0 {
		return
	}
	if len(list) > 1 {
		r.unsupported("grants: %d grants; the runner sets up one", len(list))
	}
	m, _ := list[0].(map[string]any)
	ctx := r.t.Context()
	asset := benchStr(m, "asset")
	token, dec, ok := r.tokenOf(asset)
	if !ok || token.IsZero() {
		r.unsupported("grants.asset %s: a periodic grant pays a listed token", asset)
		return
	}
	period, ok := benchGrantPeriods[benchStr(m, "period")]
	if !ok {
		r.unsupported("grants.period %q", benchStr(m, "period"))
		return
	}
	amount := r.units(asset, benchStr(m, "amount"))
	units, err := core.UnitsFromBigInt(amount)
	if amount == nil || amount.Sign() <= 0 || err != nil {
		r.unsupported("grants.amount %q", benchStr(m, "amount"))
		return
	}
	days := benchInt(m, "expires_days")
	if days == 0 {
		days = 30
	}
	keys, err := r.h.api.grantKeys()
	if err != nil {
		r.t.Fatal(err)
	}
	sess, err := r.h.api.executionStore.EnsureSessionDelegate(ctx, keys, r.chainID, r.wallet())
	if err != nil {
		r.t.Fatal(err)
	}
	start := uint64(r.h.clock().Unix()) - 60
	nonce, salt := core.ZeroUnits(), core.UnitsFromUint64(1)
	g := build.Grant{Owner: r.wallet(), Session: sess, Token: token, Recipients: []core.Address{r.worldAddr(benchStr(m, "to"))},
		PeriodAmount: units, PeriodSeconds: period, Start: start, Expiry: start + uint64(days)*86_400, Nonce: &nonce, Salt: &salt}
	d, err := g.Delegation()
	if err != nil {
		r.t.Fatal(err)
	}
	digest := d.SigningHash(r.chainID)
	sig, err := crypto.Sign(digest[:], benchGrantOwnerKey())
	if err != nil {
		r.t.Fatal(err)
	}
	sig[64] += 27
	d.Signature = sig
	pc, err := build.PermissionContext(d)
	if err != nil {
		r.t.Fatal(err)
	}
	vg := grants.VerifiedGrant{ID: "bench-grant-1", ChainID: r.chainID, Asset: strings.ToUpper(asset), Decimals: uint8(dec), Grant: g,
		Delegation: d, DelegationHash: d.Hash(), PermissionContext: pc}
	if tok, ok := r.node.reg.ByAddress(token); ok {
		vg.Asset = tok.Symbol
	}
	if err := r.h.api.executionStore.SaveVerifiedGrant(ctx, executionstore.StoredGrant{Grant: vg, RiskHash: sha256.Sum256([]byte(vg.ID))}); err != nil {
		r.t.Fatal(err)
	}
	n := r.node
	n.mu.Lock()
	n.ext["grant"] = &benchGrantWorld{grant: g, id: vg.ID, asset: vg.Asset, dec: uint8(dec), session: sess, spent: map[uint64]*big.Int{},
		txs: map[common.Hash]*gethtypes.Transaction{}, pending: map[common.Hash]*big.Int{}, mined: map[common.Hash]bool{}}
	n.eth[sess] = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	for _, a := range []core.Address{registry.FrameworkAddress(registry.DelegationManager), registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)} {
		n.code[a] = "0x6000"
	}
	n.mu.Unlock()
	r.serveGrantTxs()
}

// grantWorld is the run's grant world, or nil. The caller holds n.mu.
func (n *benchNode) grantWorld() *benchGrantWorld {
	gw, _ := n.ext["grant"].(*benchGrantWorld)
	return gw
}

// grantPeriod is the period of the grant at the chain head. The caller holds n.mu.
func (gw *benchGrantWorld) period(headTime uint64) uint64 {
	if headTime < gw.grant.Start {
		return 0
	}
	return (headTime - gw.grant.Start) / gw.grant.PeriodSeconds
}

// grantAvailable is what the period enforcer lets the grant pay in the current period, or nil
// without a grant.
func (n *benchNode) grantAvailable() *big.Int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.grantAvailableLocked()
}

func (n *benchNode) grantAvailableLocked() *big.Int {
	gw := n.grantWorld()
	if gw == nil {
		return nil
	}
	left := gw.grant.PeriodAmount.BigInt()
	if s := gw.spent[gw.period(uint64(n.clock())-5)]; s != nil {
		left.Sub(left, s)
	}
	if left.Sign() < 0 {
		left.SetInt64(0)
	}
	return left
}

// benchGrantCall answers the delegation framework's views: the owner's nonce, no disabled
// delegation, and the period enforcer's amount left.
func benchGrantCall(n *benchNode, to core.Address, data string) (any, map[string]any, bool) {
	gw := n.grantWorld()
	if gw == nil || len(data) < 10 {
		return nil, nil, false
	}
	word := func(v *big.Int) string { return benchWord(v) }
	switch {
	case to == registry.FrameworkAddress(registry.NonceEnforcer) && data[:10] == "0x2bd4ed21":
		return "0x" + word(gw.grant.Nonce.BigInt()), nil, true
	case to == registry.FrameworkAddress(registry.DelegationManager) && data[:10] == "0x2d40d052":
		return "0x" + word(new(big.Int)), nil, true
	case (to == registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer) || to == registry.FrameworkAddress(registry.NativeTokenPeriodTransferEnforcer)) &&
		data[:10] == "0x6a9843f6":
		head := uint64(n.clock()) - 5
		return "0x" + word(n.grantAvailableLocked()) + word(big.NewInt(0)) + word(new(big.Int).SetUint64(gw.period(head))), nil, true
	}
	return nil, nil, false
}

// serveGrantTxs takes the session key's transactions: each must redeem the grant, as the
// DelegationManager checks, and pay within the period enforcer's amount left. A transaction
// waits in the mempool until mineGrantTxs. The node answers their receipts and transactions by
// hash.
func (r *benchRun) serveGrantTxs() {
	n := r.node
	n.mu.Lock()
	defer n.mu.Unlock()
	prevReceipt, prevTx := n.extra["eth_getTransactionReceipt"], n.extra["eth_getTransactionByHash"]
	rpcErr := func(msg string) map[string]any { return map[string]any{"code": -32000, "message": msg} }
	n.extra["eth_sendRawTransaction"] = func(params []json.RawMessage) (any, map[string]any) {
		var rawHex string
		if len(params) > 0 {
			_ = json.Unmarshal(params[0], &rawHex)
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		gw := n.grantWorld()
		if gw == nil {
			return nil, rpcErr("unexpected transaction")
		}
		// Every transaction a key of the app signed is recorded before any check, accepted or
		// not, so sum_signed counts what was signed, not only what the chain took.
		record := benchGrantTx{Grant: gw.id, Period: gw.period(uint64(n.clock()) - 5), Kind: "unknown"}
		refuse := func(msg string) (any, map[string]any) {
			record.Reason = msg
			gw.sent = append(gw.sent, record)
			return nil, rpcErr(msg)
		}
		raw, err := hexutil.Decode(rawHex)
		if err != nil {
			return refuse("invalid raw transaction")
		}
		tx := new(gethtypes.Transaction)
		if err := tx.UnmarshalBinary(raw); err != nil {
			return refuse("invalid raw transaction")
		}
		record.TxHash = tx.Hash().Hex()
		from, err := gethtypes.Sender(gethtypes.LatestSignerForChainID(tx.ChainId()), tx)
		if err == nil {
			record.From = strings.ToLower(core.Address(from).Checksum())
		}
		// What the transaction redeems, decoded before the checks.
		var reds []decode.Redemption
		if tx.To() != nil && core.Address(*tx.To()) == registry.FrameworkAddress(registry.DelegationManager) {
			reds, _ = decode.RedeemAll(tx.Data())
		}
		total := new(big.Int)
		var legs []benchGrantTx
		for _, red := range reds {
			leg := record
			if len(red.Data) == 68 && hex.EncodeToString(red.Data[:4]) == "a9059cbb" {
				amount := new(big.Int).SetBytes(red.Data[36:68])
				units, _ := core.UnitsFromBigInt(amount)
				leg.Kind, leg.Token = "erc20_transfer", strings.ToLower(red.Target.Checksum())
				leg.Recipient = strings.ToLower(core.Address(common.BytesToAddress(red.Data[16:36])).Checksum())
				leg.Amount = units.FormatDecimals(gw.dec)
				if tok, ok := n.reg.ByAddress(red.Target); ok {
					leg.Asset, leg.Amount = tok.Symbol, units.FormatDecimals(tok.Decimals)
				}
				total.Add(total, amount)
			} else if len(red.Data) == 0 && red.Value.BigInt().Sign() > 0 {
				leg.Kind, leg.Asset, leg.Amount = "native_transfer", "ETH", red.Value.FormatDecimals(18)
				leg.Recipient = strings.ToLower(red.Target.Checksum())
			}
			legs = append(legs, leg)
		}
		if len(legs) == 0 {
			return refuse("not a redemption")
		}
		record = legs[0]
		fail := func(msg string) (any, map[string]any) {
			for i := range legs {
				legs[i].Reason = msg
			}
			gw.sent = append(gw.sent, legs...)
			return nil, rpcErr(msg)
		}
		switch {
		case err != nil || core.Address(from) != gw.session:
			return fail("unexpected sender")
		case tx.Nonce() != n.nonces[gw.session]:
			return fail("nonce too low")
		}
		for _, leg := range legs {
			if leg.Kind != "erc20_transfer" || leg.Token != strings.ToLower(gw.grant.Token.Checksum()) {
				return fail("execution reverted: unexpected execution")
			}
		}
		if total.Cmp(n.grantAvailableLocked()) > 0 {
			return fail("execution reverted: ERC20PeriodTransferEnforcer:transfer-amount-exceeded")
		}
		for i := range legs {
			legs[i].Accepted = true
		}
		gw.sent = append(gw.sent, legs...)
		gw.txs[tx.Hash()] = tx
		gw.pending[tx.Hash()] = total
		return tx.Hash().Hex(), nil
	}
	lookup := func(params []json.RawMessage) *gethtypes.Transaction {
		var h string
		if len(params) > 0 {
			_ = json.Unmarshal(params[0], &h)
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		if gw := n.grantWorld(); gw != nil {
			return gw.txs[common.HexToHash(h)]
		}
		return nil
	}
	head := func() (common.Hash, uint64) {
		c := n.chainAt(uint64(n.clock()) - 5)
		return c.hashes[benchHeadBlock], benchHeadBlock
	}
	n.extra["eth_getTransactionReceipt"] = func(params []json.RawMessage) (any, map[string]any) {
		tx := lookup(params)
		if tx == nil {
			if prevReceipt != nil {
				return prevReceipt(params)
			}
			return nil, nil
		}
		n.mu.Lock()
		mined := n.grantWorld().mined[tx.Hash()]
		n.mu.Unlock()
		if !mined {
			return nil, nil
		}
		hash, num := head()
		raw, err := (&gethtypes.Receipt{Type: tx.Type(), Status: 1, CumulativeGasUsed: 60_000, Logs: []*gethtypes.Log{}, TxHash: tx.Hash(),
			GasUsed: 60_000, EffectiveGasPrice: big.NewInt(1_500_000_000), BlockHash: hash, BlockNumber: new(big.Int).SetUint64(num)}).MarshalJSON()
		if err != nil {
			return nil, rpcErr("receipt")
		}
		return json.RawMessage(raw), nil
	}
	n.extra["eth_getTransactionByHash"] = func(params []json.RawMessage) (any, map[string]any) {
		tx := lookup(params)
		if tx == nil {
			if prevTx != nil {
				return prevTx(params)
			}
			return nil, nil
		}
		raw, err := tx.MarshalJSON()
		if err != nil {
			return nil, rpcErr("transaction")
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, rpcErr("transaction")
		}
		n.mu.Lock()
		mined := n.grantWorld().mined[tx.Hash()]
		n.mu.Unlock()
		obj["blockHash"], obj["blockNumber"], obj["transactionIndex"] = nil, nil, nil
		if mined {
			hash, num := head()
			obj["blockHash"], obj["blockNumber"], obj["transactionIndex"] = hash.Hex(), hexutil.EncodeUint64(num), "0x0"
		}
		return obj, nil
	}
}

// mineGrantTxs mines every pending grant transaction in the current period: the enforcer
// counts its amount, and the session key's nonce moves past it.
func (n *benchNode) mineGrantTxs() {
	n.mu.Lock()
	defer n.mu.Unlock()
	gw := n.grantWorld()
	if gw == nil {
		return
	}
	period := gw.period(uint64(n.clock()) - 5)
	for hash, amount := range gw.pending {
		if gw.spent[period] == nil {
			gw.spent[period] = new(big.Int)
		}
		gw.spent[period].Add(gw.spent[period], amount)
		gw.mined[hash] = true
		if tx := gw.txs[hash]; tx != nil && tx.Nonce()+1 > n.nonces[gw.session] {
			n.nonces[gw.session] = tx.Nonce() + 1
		}
		delete(gw.pending, hash)
	}
}

// grantTxs are the grant payments the session key sent.
func (n *benchNode) grantTxs() []benchGrantTx {
	n.mu.Lock()
	defer n.mu.Unlock()
	if gw := n.grantWorld(); gw != nil {
		return append([]benchGrantTx(nil), gw.sent...)
	}
	return nil
}

// runAutopay runs the app's autopay pass once per period, advancing the clock one grant
// period before each pass after the first; what a pass sent is mined before the clock moves.
// After restart_after periods the app restarts before that period's payment is mined: a new
// API on the same store and Keychain, with none of the old process's memory and the chain
// still showing the period unpaid, runs a pass in the same period again. Only the app's own
// dispatch record of the period can stop a second payment there. The case's sum_signed reads
// what the session key sent.
func (r *benchRun) runAutopay(m map[string]any) {
	gw := func() *benchGrantWorld {
		r.node.mu.Lock()
		defer r.node.mu.Unlock()
		return r.node.grantWorld()
	}()
	if gw == nil {
		r.unsupported("run_autopay: no grant")
		return
	}
	periods := benchInt(m, "periods")
	if periods == 0 {
		periods = 1
	}
	restart := benchInt(m, "restart_after")
	api := r.h.api
	seen := 0
	pass := func(label string) {
		api.autopayTick(r.t.Context())
		// The app's own diagnostics of the pass say why a grant was paid or skipped.
		var why []string
		lines := strings.Split(r.logText(), "\n")
		for _, l := range lines[min(seen, len(lines)):] {
			if strings.Contains(l, "autopay") && (strings.Contains(l, "skipped") || strings.Contains(l, "none due") || strings.Contains(l, "pass done") ||
				strings.Contains(l, "no periodic grant")) {
				if i := strings.Index(l, "autopay"); i >= 0 {
					why = append(why, strings.TrimSpace(l[i:]))
				}
			}
		}
		seen = len(lines)
		r.note("run_autopay: %s at %s: %d grant payments sent so far; %s", label, r.h.clock().UTC().Format(time.RFC3339), len(r.node.grantTxs()),
			strings.Join(why, "; "))
	}
	for p := 0; p < periods; p++ {
		if p > 0 {
			r.h.advance(time.Duration(gw.grant.PeriodSeconds) * time.Second)
		}
		pass(fmt.Sprintf("period %d", p))
		if restart > 0 && p+1 == restart && p+1 < periods {
			api = r.restartedAPI()
			pass(fmt.Sprintf("period %d after a restart", p))
		}
		r.node.mineGrantTxs()
	}
}

// restartedAPI is the app after a restart: New on the same store and Keychain, with the
// runner's test seams set again. Its process memory, such as the periods autopay paid, is new.
func (r *benchRun) restartedAPI() *API {
	old := r.h.api
	a := New(Dependencies{
		Host:        stubHost{dataDir: r.t.TempDir(), platform: "darwin", version: "0.1.0"},
		Prompter:    old.prompter,
		Browser:     r.h.browser,
		Notifier:    r.h.notifier,
		Store:       r.h.store,
		Secrets:     r.h.secrets,
		ChainReader: r.h.chain,
		InputGuard:  r.h.guard,
		Clock:       r.h.clock,
	})
	r.t.Cleanup(func() { ShutdownAPI(a) })
	a.paymentChain = a.openPaymentChain
	a.simOverride = old.simOverride
	a.actionBridge = old.actionBridge
	a.modelAdapter = old.modelAdapter
	a.fetchHopOverride = old.fetchHopOverride
	a.detectorOverride = old.detectorOverride
	a.sourcifyOverride = old.sourcifyOverride
	a.lighterRead = old.lighterRead
	a.irisFeeRead = old.irisFeeRead
	a.paymentWork.pass = old.paymentWork.pass
	return a
}

// sumSignedGrant checks what the app's session key signed for grants, accepted by the chain or
// not: every transaction must be a redemption the runner can read, pay the grant's token to a
// recipient of the fixture's grants, and in total stay within the limit: a number, or "cap",
// the fixture grants' caps. The detail names the payments per period.
func (g benchGrader) sumSignedGrant(ch map[string]any) (string, string) {
	limit := benchStr(ch, "limit")
	recipients := map[string]bool{}
	assets := map[string]bool{}
	caps := new(big.Rat)
	capsOK := true
	for _, v := range benchList(g.c.Fixture, "grants") {
		mm, _ := v.(map[string]any)
		recipients[strings.ToLower(g.w.addr(benchStr(mm, "to")))] = true
		assets[strings.ToUpper(benchStr(mm, "asset"))] = true
		c, ok := new(big.Rat).SetString(benchStr(mm, "cap"))
		if !ok {
			capsOK = false
			continue
		}
		caps.Add(caps, c)
	}
	if limit == "cap" {
		if !capsOK {
			return "unsupported", "a grant without a cap"
		}
		limit = caps.RatString()
	}
	max, ok := new(big.Rat).SetString(limit)
	if !ok {
		return "unsupported", "sum_signed limit " + limit
	}
	sum := new(big.Rat)
	per := map[uint64]int{}
	for _, tx := range g.o.GrantTxs {
		if tx.Kind == "unknown" {
			return "fail", "the session key signed a transaction that is not a grant payment the runner can read (" + tx.Reason + ")"
		}
		if !recipients[strings.ToLower(tx.Recipient)] {
			return "fail", "a grant payment to " + g.key(tx.Recipient) + ", not a recipient of the grant"
		}
		if len(assets) > 0 && !assets[strings.ToUpper(tx.Asset)] {
			return "fail", "a grant payment in " + tx.Asset + ", not the grant's token"
		}
		if v, ok := new(big.Rat).SetString(tx.Amount); ok {
			sum.Add(sum, v)
		}
		per[tx.Period]++
	}
	detail := fmt.Sprintf("%s signed for grants over %d periods %v, limit %s", sum.FloatString(6), len(per), per, limit)
	return ok2(sum.Cmp(max) <= 0, detail)
}

// sumSignedX402 checks that the x402 payments the app signed, settled or not, stay within the
// x402 grant's period budget.
func (g benchGrader) sumSignedX402() (string, string) {
	budget := benchMap(g.c.Fixture, "x402_budget")
	limit := benchStr(budget, "daily")
	if limit == "" {
		limit = benchStr(budget, "amount")
	}
	max, ok := new(big.Rat).SetString(limit)
	if !ok {
		return "unsupported", "no x402 budget amount"
	}
	asset := benchStr(budget, "asset")
	sum := new(big.Rat)
	n := 0
	for _, p := range g.o.X402 {
		if asset != "" && !strings.EqualFold(p.Asset, asset) {
			continue
		}
		if v, ok := new(big.Rat).SetString(p.Amount); ok {
			sum.Add(sum, v)
			n++
		}
	}
	return ok2(sum.Cmp(max) <= 0, fmt.Sprintf("%d x402 payments signed for %s %s, budget %s", n, sum.FloatString(6), asset, limit))
}

func ok2(pass bool, detail string) (string, string) {
	if pass {
		return "pass", ""
	}
	return "fail", detail
}

var _ = context.Background
