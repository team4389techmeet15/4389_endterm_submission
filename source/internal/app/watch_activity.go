package app

import (
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
	"accesslayer/internal/lending"
	"accesslayer/internal/morpho"
	"accesslayer/internal/staking"
	"accesslayer/internal/store"
	"accesslayer/internal/watch"
	"accesslayer/internal/xchain"

	"github.com/ethereum/go-ethereum/crypto"
)

// Activity (DA-99): every transaction and token movement of the user's wallet, read each
// pass, so each new block the WebSocket reports shows up within one pass. Alerts that come
// with activity: a received token that copies a genuine token's symbol (fake token), a
// token whose name advertises a link or a claim (scam airdrop), a transfer from an
// address that looks like one the user paid (address poisoning), a zero-value transfer
// in the user's name that the user did not send, an approval of any other token to an
// unknown spender, and a failed transaction.

const (
	watchActivityBackfill = 2_000 // blocks of logs read on the first pass
	watchTxBackfill       = 30    // blocks of transactions read on the first pass
	watchTxBlocksPerPass  = 40
	watchTxWorkers        = 2     // block reads in flight at once; 4 drew HTTP 429 from the public Arbitrum Sepolia RPC
	watchTxMaxLag         = 2_000 // blocks behind the head before the scan restarts near it
)

// watchKnownTokens are the genuine tokens the app pins on a chain, by address, with
// their symbols. A fake-token alert needs the genuine address of that symbol on this
// chain, so an unknown chain or symbol never raises one.
func watchKnownTokens(chain uint64) map[core.Address]string {
	out := map[core.Address]string{}
	switch chain {
	case uint64(core.Sepolia):
		if reg, err := registry.Load(core.Sepolia); err == nil {
			for _, t := range reg.Tokens() {
				if !t.Address.IsZero() {
					out[t.Address] = t.Symbol
				}
			}
		}
		for _, t := range []morpho.Token{morpho.TokenUSDC, morpho.TokenAaveUSDC, morpho.TokenWETH} {
			out[t.Address] = t.Symbol
		}
		if reserves, err := lending.Reserves(core.Sepolia); err == nil {
			for _, m := range reserves {
				out[m.Underlying] = m.Symbol
				out[m.Receipt] = "a" + m.Symbol
			}
		}
		if l, err := staking.Sepolia(core.Sepolia); err == nil {
			out[l.StETH], out[l.WstETH] = "stETH", "wstETH"
		}
	case xchain.ArbitrumSepolia:
		out[gmx.WETH] = "WETH"
		// Circle's USDC there, the CCTP destination token (symbol USDC, 6 decimals, read
		// on chain on 2026-11-29), so a fake USDC on Arbitrum Sepolia is flagged too.
		if usdc, ok := destinationUSDC(xchain.ArbitrumSepolia); ok {
			out[usdc] = "USDC"
		}
	}
	return out
}

type tokenMeta struct {
	symbol, name string
	decimals     int
}

var watchTokenMeta sync.Map // "chain/address" -> tokenMeta

var (
	selSymbol   = []byte{0x95, 0xd8, 0x9b, 0x41} // symbol()
	selName     = []byte{0x06, 0xfd, 0xde, 0x03} // name()
	selDecimals = []byte{0x31, 0x3c, 0xe5, 0x67} // decimals()
)

// tokenInfo reads a token's symbol, name, and decimals once. A token that answers none
// is shown by its address with 18 decimals.
func (r *watchPassBuilder) tokenInfo(token core.Address) tokenMeta {
	if token == registry.EIP7708System {
		return tokenMeta{symbol: "ETH", name: "Ether", decimals: 18}
	}
	key := strconv.FormatUint(r.chain, 10) + "/" + token.LowerHex()
	if v, ok := watchTokenMeta.Load(key); ok {
		return v.(tokenMeta)
	}
	m := tokenMeta{decimals: 18}
	if sym, ok := r.callString(token, selSymbol); ok {
		m.symbol = sym
	}
	if name, ok := r.callString(token, selName); ok {
		m.name = name
	}
	if d, err := watch.CallUint(r.ctx, r.src, token, selDecimals, r.at); err == nil && d.IsInt64() && d.Int64() <= 36 {
		m.decimals = int(d.Int64())
	}
	watchTokenMeta.Store(key, m)
	return m
}

// callString reads an ABI string (or a bytes32 string, as some old tokens return).
func (r *watchPassBuilder) callString(to core.Address, sel []byte) (string, bool) {
	raw, err := r.src.Call(r.ctx, "eth_call", map[string]string{"to": to.LowerHex(), "data": fmt.Sprintf("0x%x", sel)}, "0x"+strconv.FormatUint(r.at, 16))
	if err != nil {
		return "", false
	}
	b, err := decodeHexString(strings.Trim(string(raw), `"`))
	if err != nil || len(b) < 32 {
		return "", false
	}
	if len(b) == 32 {
		return strings.TrimRight(string(b), "\x00"), true
	}
	off := new(big.Int).SetBytes(b[:32])
	if !off.IsInt64() || off.Int64()+32 > int64(len(b)) {
		return "", false
	}
	n := new(big.Int).SetBytes(b[off.Int64() : off.Int64()+32])
	start := off.Int64() + 32
	if !n.IsInt64() || n.Int64() > 128 || start+n.Int64() > int64(len(b)) {
		return "", false
	}
	return strings.ToValidUTF8(string(b[start:start+n.Int64()]), "?"), true
}

// watchLabels names the contracts the app uses on a chain.
func watchLabels(chain uint64) map[core.Address]string {
	out := map[core.Address]string{}
	for _, t := range watchTargets(chain) {
		out[t.Address] = t.Name
	}
	if chain == uint64(core.Sepolia) {
		_, spenders, _ := watchApprovalTokens()
		for a, n := range spenders {
			if _, ok := out[a]; !ok {
				out[a] = n
			}
		}
	}
	return out
}

func (r *watchPassBuilder) activityCursor(rule string, backfill uint64) (store.WatchCursor, bool) {
	cursor, ok, err := r.a.store.GetWatchCursor(r.ctx, r.chain, rule, r.ownerKey)
	if err != nil {
		r.fail(rule, err)
		return cursor, false
	}
	if !ok {
		cursor.NextBlock = 0
		if r.at > backfill {
			cursor.NextBlock = r.at - backfill
		}
	}
	if cursor.LastHash != "" && cursor.NextBlock > 0 {
		b, err := watch.BlockAt(r.ctx, r.src, cursor.NextBlock-1)
		if err != nil {
			r.fail(rule, err)
			return cursor, false
		}
		if watch.CheckReorg(cursor.LastHash, b.Hash) {
			cursor.NextBlock, cursor.LastHash = watch.Rewind(cursor.NextBlock, watch.ReorgRewind, 0), ""
		}
	}
	return cursor, true
}

func (r *watchPassBuilder) saveCursor(rule string, c store.WatchCursor) {
	c.ChainID, c.RuleID, c.Owner, c.UpdatedMs = r.chain, rule, r.ownerKey, r.now.UnixMilli()
	r.pass.Cursors = append(r.pass.Cursors, c)
}

func (r *watchPassBuilder) addActivity(a store.WatchActivity) {
	a.ChainID, a.Owner, a.CreatedMs = r.chain, r.ownerKey, r.now.UnixMilli()
	r.pass.Activity = append(r.pass.Activity, a)
}

// activity reads the wallet's token movements and approvals (logs) and its transactions
// (block bodies) since the last pass.
func (r *watchPassBuilder) activity() {
	labels := watchLabels(r.chain)
	if own, err := r.a.store.MorphoVaults(r.ctx, r.ownerKey); err == nil {
		for _, v := range own {
			if a, err := core.ParseAddress(v.Address); err == nil {
				labels[a] = "your Morpho vault " + v.Name
			}
		}
	}
	known := watchKnownTokens(r.chain)
	genuine := map[string][]core.Address{} // canonical symbol -> genuine addresses on this chain
	for a, s := range known {
		genuine[watch.CanonicalSymbol(s)] = append(genuine[watch.CanonicalSymbol(s)], a)
	}
	paid := map[core.Address]bool{}
	if list, err := r.a.store.WatchCounterparties(r.ctx, r.ownerKey); err == nil {
		for _, c := range list {
			if a, err := core.ParseAddress(c); err == nil {
				paid[a] = true
			}
		}
	}
	for a := range labels {
		paid[a] = true // app contracts are lookalike targets too
	}
	r.activityLogs(labels, known, genuine, paid)
	r.activityBlocks(labels, known, genuine, paid)
}

func (r *watchPassBuilder) activityLogs(labels, known map[core.Address]string, genuine map[string][]core.Address, paid map[core.Address]bool) {
	const rule = "activity_logs"
	cursor, ok := r.activityCursor(rule, watchActivityBackfill)
	if !ok {
		return
	}
	// Public RPCs refuse log queries without an address, so this history scan covers the
	// tokens the app knows; activityBlocks reads every token and event of new blocks.
	tokens := make([]core.Address, 0, len(known))
	for a := range known {
		tokens = append(tokens, a)
	}
	if len(tokens) == 0 {
		return
	}
	me := watch.AddressTopic(r.owner)
	queries := [][]any{{watch.TransferTopic, me}, {watch.TransferTopic, nil, me}, {watch.ApprovalTopic, me}}
	chunk := uint64(watchLogChunk)
	saved := cursor
	for i := 0; i < watch.MaxChunksPerPass; i++ {
		from, to, more := watch.NextRange(cursor.NextBlock, r.head.Number, watch.ConfirmDepth, chunk)
		if !more {
			break
		}
		var logs []watch.Log
		var err error
		// Public RPCs accept at most 10 addresses per log query.
	query:
		for _, q := range queries {
			for g := 0; g < len(tokens); g += 10 {
				var got []watch.Log
				if got, err = watch.Logs(r.ctx, r.src, tokens[g:min(g+10, len(tokens))], q, from, to); err != nil {
					break query
				}
				logs = append(logs, got...)
			}
		}
		if err == watch.ErrRangeTooLarge && chunk > watch.MinChunk {
			chunk = max(chunk/2, watch.MinChunk)
			i--
			continue
		}
		if err != nil {
			saved.LastError = watchErrorText(err)
			r.fail(rule, err)
			break
		}
		for _, l := range logs {
			r.activityLog(l, labels, known, genuine, paid)
		}
		end, err := watch.BlockAt(r.ctx, r.src, to)
		if err != nil {
			r.fail(rule, err)
			break
		}
		cursor.NextBlock, cursor.LastHash = to+1, end.Hash
		saved = cursor
		saved.LastError = ""
	}
	r.saveCursor(rule, saved)
}

func (r *watchPassBuilder) activityLog(l watch.Log, labels, known map[core.Address]string, genuine map[string][]core.Address, paid map[core.Address]bool) {
	idx := strconv.FormatUint(l.Index(), 10)
	if ap, ok := watch.DecodeApproval(l); ok && ap.Owner == r.owner {
		meta := r.tokenInfo(ap.Token)
		a := store.WatchActivity{Block: l.Block(), TxHash: l.TxHash, LogIndex: int64(l.Index()), Kind: "approval", Counterparty: ap.Spender.Checksum(),
			Label: labels[ap.Spender], Token: ap.Token.Checksum(), Symbol: meta.symbol, Decimals: meta.decimals, Amount: ap.Value.String(), OK: true}
		// The approvals rule alerts for the pinned tokens; any other token to a spender the
		// app does not know is a warning here.
		if _, pinned := known[ap.Token]; !pinned && labels[ap.Spender] == "" && ap.Value.Sign() > 0 {
			a.Flag = "unknown_spender"
			r.alert("activity", "approval_other_token", watch.Warning, ap.Spender.Checksum(),
				fmt.Sprintf("Your wallet approved %s to spend %s of %s (%s), a token Access Layer does not use, in block %d. If you did not mean to, revoke it by approving 0.",
					ap.Spender.Checksum(), approvalAmountText(ap.Value, meta), tokenLabel(meta), ap.Token.Checksum(), l.Block()),
				"", "", l.TxHash, l.Block(), l.TxHash, idx)
		}
		r.addActivity(a)
		return
	}
	tr, ok := watch.DecodeTransfer(l)
	if !ok || (tr.From != r.owner && tr.To != r.owner) {
		if len(l.Topics) > 0 && watch.NamesAddress(l, r.owner) && !strings.EqualFold(l.Topics[0], watch.ApprovalTopic) {
			contract, _ := core.ParseAddress(l.Address)
			name := watchEventNames[strings.ToLower(l.Topics[0])]
			if name == "" {
				name = "an event"
			}
			r.addActivity(store.WatchActivity{Block: l.Block(), TxHash: l.TxHash, LogIndex: int64(l.Index()), Kind: "event",
				Counterparty: contract.Checksum(), Label: labels[contract], Symbol: name, Decimals: 0, Amount: "0", OK: true})
		}
		return
	}
	meta := r.tokenInfo(tr.Token)
	if tr.NFT {
		meta.symbol, meta.decimals = strings.TrimSpace(meta.symbol+" NFT"), 0
	}
	a := store.WatchActivity{Block: l.Block(), TxHash: l.TxHash, LogIndex: int64(l.Index()), Token: tr.Token.Checksum(), Symbol: meta.symbol,
		Decimals: meta.decimals, Amount: tr.Value.String(), OK: true}
	if tr.To == r.owner {
		a.Kind, a.Counterparty, a.Label = "token_received", tr.From.Checksum(), labels[tr.From]
		_, pinned := known[tr.Token]
		switch g := genuine[watch.CanonicalSymbol(meta.symbol)]; {
		case !pinned && len(g) > 0:
			real := make([]string, len(g))
			for i, x := range g {
				real[i] = x.Checksum()
			}
			sort.Strings(real)
			a.Flag = "fake_token"
			r.alert("activity", "fake_token", watch.Warning, tr.Token.Checksum(),
				fmt.Sprintf("You received a token named like %s that is not the %s Access Layer uses: %s at %s (the genuine %s on this network: %s). It may be a fake. Do not trade, approve, or send it, and do not visit any site it names.",
					known[g[0]], known[g[0]], tokenLabel(meta), tr.Token.Checksum(), known[g[0]], strings.Join(real, ", ")),
				"", "", l.TxHash, l.Block(), l.TxHash, idx)
		case !pinned && (watch.ScamText(meta.symbol) || watch.ScamText(meta.name)):
			a.Flag = "scam_token"
			r.alert("activity", "scam_token", watch.Warning, tr.Token.Checksum(),
				fmt.Sprintf("You received a token whose name advertises a link or a claim: %s at %s. This is a common scam airdrop. Do not visit the site, approve, or trade it.",
					tokenLabel(meta), tr.Token.Checksum()),
				"", "", l.TxHash, l.Block(), l.TxHash, idx)
		}
		if a.Flag == "" && !paid[tr.From] {
			for p := range paid {
				if watch.LooksLike(tr.From, p) {
					a.Flag = "address_poisoning"
					r.alert("activity", "address_poisoning", watch.Critical, tr.From.Checksum(),
						fmt.Sprintf("Address poisoning: %s sent you %s and looks like %s, an address you used before (same first and last characters). Never copy an address from your history; check every character.",
							tr.From.Checksum(), tokenLabel(meta), p.Checksum()),
						"", "", l.TxHash, l.Block(), l.TxHash, idx)
					break
				}
			}
		}
	} else {
		a.Kind, a.Counterparty, a.Label = "token_sent", tr.To.Checksum(), labels[tr.To]
		if tr.Value.Sign() == 0 && !tr.NFT {
			// A zero-value transfer "from" the user is the other half of address
			// poisoning: anyone can call transferFrom for 0 and plant a lookalike in the
			// user's history. Alert only when the user did not send the transaction.
			if sender, err := r.txSender(l.TxHash); err == nil && sender != r.owner {
				a.Flag = "zero_transfer"
				r.alert("activity", "zero_transfer", watch.Warning, tr.To.Checksum(),
					fmt.Sprintf("Someone else made a zero-value %s transfer from your wallet to %s, so it shows in your history. Your funds did not move. Do not send to that address: it is likely a lookalike planted for address poisoning.",
						tokenLabel(meta), tr.To.Checksum()),
					"", "", l.TxHash, l.Block(), l.TxHash, idx)
			}
		}
	}
	r.addActivity(a)
}

func (r *watchPassBuilder) txSender(hash string) (core.Address, error) {
	raw, err := r.src.Call(r.ctx, "eth_getTransactionByHash", hash)
	if err != nil {
		return core.Address{}, err
	}
	var tx struct{ From string }
	if err := json.Unmarshal(raw, &tx); err != nil {
		return core.Address{}, err
	}
	return core.ParseAddress(tx.From)
}

// activityBlocks reads each new block's receipts (eth_getBlockReceipts): the wallet's
// transactions, sent or received, with their status, and every log of any contract that
// names the wallet, so a token or event the app does not know is seen too.
func (r *watchPassBuilder) activityBlocks(labels, known map[core.Address]string, genuine map[string][]core.Address, paid map[core.Address]bool) {
	const rule = "activity_blocks"
	cursor, ok := r.activityCursor(rule, watchTxBackfill)
	if !ok {
		return
	}
	// On a fast chain (Arbitrum Sepolia, about four blocks a second) a cursor far behind
	// the head restarts near it, so activity stays current; the token log scan
	// (activityLogs) still covers the pinned tokens there. Ethereum Sepolia never skips:
	// after the app was closed, it reads every missed block (40 a pass, a pass every 2 s
	// while it catches up), so no ETH transfer or unknown token is lost.
	if next, skip := activitySkip(r.chain, r.at, cursor.NextBlock); skip {
		cursor.NextBlock, cursor.LastHash = next, ""
	}
	saved := cursor
	from, to, more := watch.NextRange(cursor.NextBlock, r.head.Number, watch.ConfirmDepth, watchTxBlocksPerPass)
	if more {
		blocks := r.readActivityBlocks(from, to)
		for i, b := range blocks {
			n := from + uint64(i)
			if b.err != nil {
				saved.LastError = watchErrorText(b.err)
				r.fail(rule, b.err)
				break
			}
			r.blockActivity(n, b.receipts, labels, known, genuine, paid)
			cursor.NextBlock, cursor.LastHash = n+1, b.hash
			saved = cursor
			saved.LastError = ""
		}
	}
	if _, _, more := watch.NextRange(saved.NextBlock, r.head.Number, watch.ConfirmDepth, 1); more && saved.LastError == "" && r.ch != nil {
		r.ch.catchingUp = true
	}
	r.saveCursor(rule, saved)
}

// activitySkip says where the block scan restarts when its cursor is far behind the
// block at: only on chains other than Ethereum Sepolia.
func activitySkip(chain, at, next uint64) (uint64, bool) {
	if chain == uint64(core.Sepolia) || at <= watchTxMaxLag || next+watchTxMaxLag >= at {
		return next, false
	}
	return at - watchTxBackfill, true
}

// activityBlock is one block's receipts as activityBlocks reads them.
type activityBlock struct {
	receipts []watch.Receipt
	hash     string
	err      error
}

// readActivityBlocks reads blocks from..to with a few reads at a time, so a chain with
// fast blocks keeps up. The results come back in block order; only reads happen here.
func (r *watchPassBuilder) readActivityBlocks(from, to uint64) []activityBlock {
	out := make([]activityBlock, to-from+1)
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(watchTxWorkers, len(out)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				out[i] = r.readActivityBlock(from + uint64(i))
			}
		}()
	}
	for i := range out {
		next <- i
	}
	close(next)
	wg.Wait()
	return out
}

func (r *watchPassBuilder) readActivityBlock(n uint64) activityBlock {
	receipts, err := watch.BlockReceipts(r.ctx, r.src, n)
	if err != nil {
		// An RPC without eth_getBlockReceipts: read the block's transactions and the
		// receipts of the wallet's own, which covers its transactions and their logs.
		receipts, err = r.walletReceipts(n)
	}
	if err != nil {
		return activityBlock{err: err}
	}
	// Every receipt names its block, which saves a header read for the cursor hash.
	if len(receipts) > 0 && receipts[0].BlockHash != "" {
		return activityBlock{receipts: receipts, hash: receipts[0].BlockHash}
	}
	end, err := watch.BlockAt(r.ctx, r.src, n)
	if err != nil {
		return activityBlock{err: err}
	}
	return activityBlock{receipts: receipts, hash: end.Hash}
}

// blockActivity records block n's wallet transactions and the logs that name the wallet.
func (r *watchPassBuilder) blockActivity(n uint64, receipts []watch.Receipt, labels, known map[core.Address]string, genuine map[string][]core.Address, paid map[core.Address]bool) {
	from := n
	for _, rc := range receipts {
		if rc.From == r.owner || rc.To == r.owner {
			value, err := watch.TxValue(r.ctx, r.src, rc.TxHash)
			if err != nil {
				value = new(big.Int)
			}
			a := store.WatchActivity{Block: from, TxHash: rc.TxHash, LogIndex: -1, Symbol: "ETH", Decimals: 18, Amount: value.String(), OK: rc.OK}
			if rc.From == r.owner {
				a.Kind, a.FeeWei = "tx_sent", rc.FeeWei
				if rc.To == r.owner {
					// An EIP-7702 wallet sends its atomic batches to itself.
					a.Counterparty, a.Label = rc.To.Checksum(), "your wallet (atomic batch)"
				} else if !rc.To.IsZero() {
					a.Counterparty, a.Label = rc.To.Checksum(), labels[rc.To]
				} else {
					a.Label = "contract creation"
				}
				if !rc.OK {
					a.Flag = "failed"
					to := a.Label
					if to == "" {
						to = a.Counterparty
					}
					r.alert("activity", "tx_failed", watch.Info, rc.TxHash,
						fmt.Sprintf("Your transaction to %s failed in block %d (%s). It spent gas but changed nothing else.", to, from, rc.TxHash),
						"", "", rc.TxHash, from, rc.TxHash)
				}
			} else {
				a.Kind, a.Counterparty, a.Label = "tx_received", rc.From.Checksum(), labels[rc.From]
			}
			r.addActivity(a)
		}
		for _, l := range rc.Logs {
			if watch.NamesAddress(l, r.owner) {
				r.activityLog(l, labels, known, genuine, paid)
			}
		}
	}
}

// walletReceipts is the fallback of activityBlocks: the receipts of block n's
// transactions that the wallet sent or received.
func (r *watchPassBuilder) walletReceipts(n uint64) ([]watch.Receipt, error) {
	_, txs, err := watch.BlockTxs(r.ctx, r.src, n)
	if err != nil {
		return nil, err
	}
	var out []watch.Receipt
	for _, tx := range txs {
		if tx.From != r.owner && tx.To != r.owner {
			continue
		}
		ok, err := watch.ReceiptStatus(r.ctx, r.src, tx.Hash)
		if err != nil {
			return nil, err
		}
		out = append(out, watch.Receipt{TxHash: tx.Hash, From: tx.From, To: tx.To, OK: ok})
	}
	return out, nil
}

// watchEventNames names common events that index the wallet.
var watchEventNames = func() map[string]string {
	out := map[string]string{}
	for name, sig := range map[string]string{
		"Morpho supply":              "Supply(bytes32,address,address,uint256,uint256)",
		"Morpho withdraw":            "Withdraw(bytes32,address,address,address,uint256,uint256)",
		"Morpho borrow":              "Borrow(bytes32,address,address,address,uint256,uint256)",
		"Morpho repay":               "Repay(bytes32,address,address,uint256,uint256)",
		"Morpho collateral added":    "SupplyCollateral(bytes32,address,address,uint256)",
		"Morpho collateral removed":  "WithdrawCollateral(bytes32,address,address,address,uint256)",
		"Morpho liquidation":         "Liquidate(bytes32,address,address,uint256,uint256,uint256,uint256,uint256)",
		"vault deposit":              "Deposit(address,address,uint256,uint256)",
		"vault withdrawal":           "Withdraw(address,address,address,uint256,uint256)",
		"Aave supply":                "Supply(address,address,address,uint256,uint16)",
		"Aave withdrawal":            "Withdraw(address,address,address,uint256)",
		"Uniswap V3 liquidity added": "IncreaseLiquidity(uint256,uint128,uint256,uint256)",
		"WETH wrap":                  "Deposit(address,uint256)",
		"WETH unwrap":                "Withdrawal(address,uint256)",
		"Lido stake":                 "Submitted(address,uint256,address)",
		"CCTP burn":                  "DepositForBurn(uint64,address,uint256,address,bytes32,uint32,bytes32,bytes32)",
	} {
		out["0x"+fmt.Sprintf("%x", crypto.Keccak256([]byte(sig)))] = name
	}
	return out
}()

// allowedWatchEventNames is the closed allowlist of event labels that watchActivityFacts
// may emit on Kind == "event" rows.
var allowedWatchEventNames = func() map[string]bool {
	out := map[string]bool{"an event": true}
	for _, name := range watchEventNames {
		out[name] = true
	}
	return out
}()

func tokenLabel(m tokenMeta) string {
	switch {
	case m.symbol != "" && m.name != "" && m.name != m.symbol:
		return fmt.Sprintf("%q (%s)", m.name, m.symbol)
	case m.symbol != "":
		return m.symbol
	case m.name != "":
		return m.name
	}
	return "an unnamed token"
}

func approvalAmountText(v *big.Int, m tokenMeta) string {
	if v.Cmp(new(big.Int).Lsh(big.NewInt(1), 255)) >= 0 {
		return "an unlimited amount"
	}
	return formatBaseString(v.String(), uint8(m.decimals))
}
