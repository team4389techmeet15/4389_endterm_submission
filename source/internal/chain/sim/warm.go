package sim

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

const defaultWarmConcurrency = 16

// warm pre-populates the local Anvil fork's account and storage cache in
// parallel (DT-41) before simulation reads run sequentially.
//
// Warming is skipped on local Devnet (31337), where reads are already local.
// Every value used by simulation comes from the same upstream at the pinned
// block N, either read by Anvil itself or preloaded by preloadStorage, so all
// warming errors are ignored cleanly.
func (s *AnvilSimulator) warm(
	ctx context.Context,
	head read.Head,
	payload chain.Payload,
	funder core.Address,
	payments []chain.Payment,
	reg registry.Registry,
) {
	if s.cfg.ChainID == core.Anvil || s.cfg.DisableWarming || s.cfg.Source == nil || head.Hash == ([32]byte{}) {
		return
	}
	if ctx.Err() != nil {
		return
	}

	var calls []map[string]any
	if s.cfg.AllowAccessListWarming {
		calls = append(calls, map[string]any{
			"from":  payload.From.LowerHex(),
			"to":    payload.To.LowerHex(),
			"value": hexutil.EncodeBig(payload.Value.BigInt()),
			"data":  hexutil.Encode(payload.Data),
		})
		// An EIP-7702 batch calls the sender itself. At block N the sender is
		// usually not delegated yet, so the call above predicts nothing. Predict
		// each inner call from the sender as well. A later call can revert where it
		// depends on an earlier one (a sale after its approval); the slots it
		// touched before the revert still come back.
		if payload.To == payload.From {
			if inner, err := decode.Batch(payload.Data); err == nil {
				for _, c := range inner {
					calls = append(calls, map[string]any{
						"from":  payload.From.LowerHex(),
						"to":    c.To.LowerHex(),
						"value": hexutil.EncodeBig(c.Value.BigInt()),
						"data":  hexutil.Encode(c.Data),
					})
				}
			}
		}
	}

	type tokOwner struct {
		token core.Address
		owner core.Address
	}
	seenBalCalls := make(map[tokOwner]bool)
	addBalanceCall := func(token, owner core.Address) {
		if token.IsZero() || owner.IsZero() {
			return
		}
		k := tokOwner{token: token, owner: owner}
		if seenBalCalls[k] {
			return
		}
		seenBalCalls[k] = true
		calls = append(calls, map[string]any{
			"to":   token.LowerHex(),
			"data": hexutil.Encode(encodeBalanceOf(owner)),
		})
	}

	accounts := []core.Address{payload.From, payload.To}
	if !funder.IsZero() {
		accounts = append(accounts, funder)
	}
	for _, tok := range reg.Tokens() {
		if tok.IsNative() {
			continue
		}
		addBalanceCall(tok.Address, payload.From)
		if !funder.IsZero() {
			addBalanceCall(tok.Address, funder)
		}
	}
	for _, p := range payments {
		accounts = append(accounts, p.To)
		if !p.IsNative() {
			addBalanceCall(p.Token, p.To)
		}
	}

	blockRef := map[string]string{"blockHash": hexutil.Encode(head.Hash[:])}
	lists := make([]types.AccessList, len(calls))
	var wg sync.WaitGroup
	for i, c := range calls {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(idx int, callObj map[string]any) {
			defer wg.Done()
			raw, err := s.cfg.Source.Call(ctx, "eth_createAccessList", callObj, blockRef)
			if err != nil {
				return
			}
			var out struct {
				AccessList types.AccessList `json:"accessList"`
			}
			if json.Unmarshal(raw, &out) == nil {
				lists[idx] = out.AccessList
			}
		}(i, c)
	}
	wg.Wait()

	if ctx.Err() != nil {
		return
	}

	type warmRead struct {
		method string
		args   []any
	}
	var accountReads []warmRead
	seenAccounts := make(map[common.Address]bool)
	addAccount := func(a common.Address) {
		if a == (common.Address{}) || seenAccounts[a] {
			return
		}
		seenAccounts[a] = true
		// Anvil fetches balance, nonce, and code together when an account is first touched.
		accountReads = append(accountReads, warmRead{
			method: "eth_getBalance",
			args:   []any{a.Hex(), "latest"},
		})
	}
	for _, a := range accounts {
		addAccount(common.Address(a))
	}

	var slots []storageSlot
	seenSlots := make(map[common.Address]map[common.Hash]bool)
	for _, al := range lists {
		for _, tuple := range al {
			addAccount(tuple.Address)
			if len(tuple.StorageKeys) == 0 {
				continue
			}
			if seenSlots[tuple.Address] == nil {
				seenSlots[tuple.Address] = make(map[common.Hash]bool, len(tuple.StorageKeys))
			}
			for _, key := range tuple.StorageKeys {
				if seenSlots[tuple.Address][key] {
					continue
				}
				seenSlots[tuple.Address][key] = true
				slots = append(slots, storageSlot{addr: tuple.Address, key: key})
			}
		}
	}

	concurrency := s.cfg.WarmConcurrency
	if concurrency <= 0 {
		concurrency = defaultWarmConcurrency
	}
	run := func(reads []warmRead) {
		sem := make(chan struct{}, concurrency)
		var rwg sync.WaitGroup
		for _, r := range reads {
			if ctx.Err() != nil {
				break
			}
			sem <- struct{}{}
			rwg.Add(1)
			go func(wr warmRead) {
				defer rwg.Done()
				defer func() { <-sem }()
				_, _ = s.anvil.call(ctx, wr.method, wr.args...)
			}(r)
		}
		rwg.Wait()
	}

	// Accounts first, so anvil_setStorageAt below finds them already loaded.
	run(accountReads)
	if ctx.Err() != nil {
		return
	}
	// Storage: read the predicted slots from the source in batched requests
	// pinned to the fork block, and load them into Anvil. Each upstream round
	// trip can take over a second over Tor; without this, Anvil fetches every
	// slot through the relay one request at a time. Slots the batch did not
	// return are warmed the old way, through Anvil's own fork reads.
	missed := s.preloadStorage(ctx, head.Hash, slots, concurrency)
	var slotReads []warmRead
	for _, sl := range missed {
		slotReads = append(slotReads, warmRead{
			method: "eth_getStorageAt",
			args:   []any{sl.addr.Hex(), sl.key.Hex(), "latest"},
		})
	}
	run(slotReads)
}

// storageSlot is one contract storage slot predicted by eth_createAccessList.
type storageSlot struct {
	addr common.Address
	key  common.Hash
}

// storageBatchSize bounds one batched eth_getStorageAt request (about 18 KiB,
// under the read client's 64 KiB request cap).
const storageBatchSize = 100

// preloadStorage reads slots from the upstream source pinned to blockHash via EIP-1898
// in batched JSON-RPC requests and writes them into the fork with anvil_setStorageAt.
// If the upstream does not support EIP-1898 blockHash parameters or batching, it skips
// preloading and returns the missed slots so Anvil fetches them through the pinned fork.
func (s *AnvilSimulator) preloadStorage(ctx context.Context, blockHash [32]byte, slots []storageSlot, concurrency int) []storageSlot {
	bc, ok := s.cfg.Source.(read.BatchCaller)
	if !ok || len(slots) == 0 || blockHash == ([32]byte{}) {
		return slots
	}
	blockRef := map[string]string{"blockHash": hexutil.Encode(blockHash[:])}
	values := make([]common.Hash, len(slots))
	have := make([]bool, len(slots))
	for start := 0; start < len(slots) && ctx.Err() == nil; start += storageBatchSize {
		end := min(start+storageBatchSize, len(slots))
		calls := make([]rpc.BatchCall, 0, end-start)
		for _, sl := range slots[start:end] {
			calls = append(calls, rpc.BatchCall{Method: "eth_getStorageAt", Args: []any{sl.addr.Hex(), sl.key.Hex(), blockRef}})
		}
		results, err := bc.CallBatch(ctx, calls)
		if err != nil || len(results) != len(calls) {
			continue
		}
		for i, r := range results {
			if r.Err != nil {
				continue
			}
			if v, ok := parseStorageWord(r.Result); ok {
				values[start+i], have[start+i] = v, true
			}
		}
	}

	var (
		mu     sync.Mutex
		missed []storageSlot
		wg     sync.WaitGroup
	)
	sem := make(chan struct{}, concurrency)
	for i, sl := range slots {
		if !have[i] || ctx.Err() != nil {
			mu.Lock()
			missed = append(missed, sl)
			mu.Unlock()
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(sl storageSlot, v common.Hash) {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := s.anvil.call(ctx, "anvil_setStorageAt", sl.addr.Hex(), sl.key.Hex(), v.Hex()); err != nil {
				mu.Lock()
				missed = append(missed, sl)
				mu.Unlock()
			}
		}(sl, values[i])
	}
	wg.Wait()
	return missed
}

// parseStorageWord accepts an eth_getStorageAt result: a JSON string of at
// most 32 bytes of hex. It left-pads shorter values.
func parseStorageWord(raw json.RawMessage) (common.Hash, bool) {
	var str string
	if json.Unmarshal(raw, &str) != nil || !strings.HasPrefix(str, "0x") {
		return common.Hash{}, false
	}
	digits := str[2:]
	if len(digits) == 0 || len(digits) > 64 {
		return common.Hash{}, false
	}
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return common.Hash{}, false
		}
	}
	return common.HexToHash(str), true
}
