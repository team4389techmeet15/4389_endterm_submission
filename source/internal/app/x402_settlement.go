package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/store"
	"accesslayer/internal/x402"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	x402LeafSpentTopic = crypto.Keccak256Hash([]byte("IncreasedSpentMap(address,address,bytes32,uint256,uint256)"))
	x402TransferTopic  = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
)

func paymentTransactionHash(text string) (common.Hash, bool) {
	var hash common.Hash
	err := hash.UnmarshalText([]byte(text))
	return hash, err == nil && hash != (common.Hash{})
}

// Settled records what the merchant reported. Chain reconciliation establishes finality.
func (p *x402Payer) Settled(ctx context.Context, _ string, response string, ok bool) {
	if p.last == "" {
		return
	}
	id := p.last
	p.last = ""
	status, tx, reason := "unknown", "", ""
	if s, err := x402.DecodeSettlement(response); err == nil && s.Network == x402.Network(p.lastChain) {
		if hash, valid := paymentTransactionHash(s.Transaction); valid {
			tx = hash.Hex()
		}
		if s.Success && tx != "" {
			status = "reported"
		} else if !s.Success {
			status = "failed"
		}
	} else if !ok {
		status = "failed"
	}
	if status == "failed" {
		reason = "The paid request did not report success."
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := p.a.store.RecordX402MerchantResponse(writeCtx, id, status, tx, reason, p.a.clock().UnixMilli()); err != nil {
		logCause("x402 record payment response", err)
	}
	p.a.notifyX402()
}

func (a *API) notifyX402() {
	if a.notifier != nil {
		a.notifier.Notify(Notice{Kind: "x402.updated"})
	}
}

func (a *API) reconcileX402Payments(ctx context.Context) {
	if a.executionStore == nil || a.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	scope, err := a.grantScope(ctx)
	if err != nil {
		return
	}
	payments, err := a.store.PendingX402Payments(ctx, scope.profile.ChainID, scope.owner.Checksum())
	if err != nil || len(payments) == 0 {
		return
	}
	rt, err := a.openChainAtProfile(context.WithValue(ctx, passiveChainKey{}, true), scope.profile.ChainID, &scope.profile)
	if err != nil {
		return
	}
	defer rt.close()
	devnet := observe.IsDevnet(scope.profile.ChainID)
	tag := "finalized"
	if devnet {
		tag = "latest"
	}
	head, err := read.FetchVerifiedHeader(ctx, rt.rpc, tag)
	if err != nil {
		return
	}
	for _, p := range payments {
		if ctx.Err() != nil {
			return
		}
		if err := a.store.MarkX402ReconcileAttempt(ctx, p.ID, a.clock().UnixMilli()); err != nil {
			return
		}
		leaf, valid := paymentTransactionHash(p.RedelegationHash)
		if !valid {
			continue
		}
		if hash, ok := paymentTransactionHash(p.SettlementTx); ok && a.confirmX402Receipt(ctx, rt, devnet, p, leaf, hash) {
			continue
		}
		from := max(p.AuthorizedBlock, p.ScanFromBlock)
		if from > head.Number {
			continue
		}
		to := min(head.Number, from+rt.reader.LogChunk()-1)
		filter := map[string]any{
			"fromBlock": hexutil.EncodeUint64(from), "toBlock": hexutil.EncodeUint64(to),
			"address": x402LeafEnforcer().Hex(), "topics": x402LeafTopics(p, leaf),
		}
		raw, err := rt.rpc.Call(ctx, "eth_getLogs", filter)
		var logs []types.Log
		if err != nil || json.Unmarshal(raw, &logs) != nil || logs == nil {
			continue
		}
		if len(logs) > 0 {
			for _, entry := range logs {
				if entry.Address == x402LeafEnforcer() && entry.TxHash != (common.Hash{}) &&
					a.confirmX402Receipt(ctx, rt, devnet, p, leaf, entry.TxHash) {
					break
				}
			}
			continue
		}
		end := head
		if to != head.Number {
			end, err = read.FetchVerifiedHeader(ctx, rt.rpc, hexutil.EncodeUint64(to))
		}
		if err == nil && end.Number == to {
			complete := end.TimeUnix >= p.Expiry
			if err := a.store.AdvanceX402SettlementScan(ctx, p.ID, to+1, complete); err == nil && complete {
				a.notifyX402()
			}
		}
	}
}

func x402LeafEnforcer() common.Address {
	return common.Address(registry.FrameworkAddress(registry.ERC20TransferAmountEnforcer))
}

func addressTopic(address string) common.Hash {
	return common.BytesToHash(common.HexToAddress(address).Bytes())
}

// x402Redeemers returns the topics of the facilitators that may redeem p.
func x402Redeemers(p store.X402Payment) []common.Hash {
	var out []common.Hash
	for _, a := range strings.Split(p.Facilitator, ",") {
		out = append(out, addressTopic(a))
	}
	return out
}

// x402LeafTopics filters IncreasedSpentMap(sender, redeemer, delegationHash) logs of p's
// leaf: the manager calls the enforcer, and the redeemer is any listed facilitator.
func x402LeafTopics(p store.X402Payment, leaf common.Hash) []any {
	return []any{
		x402LeafSpentTopic, addressTopic(registry.FrameworkAddress(registry.DelegationManager).Checksum()),
		x402Redeemers(p), leaf,
	}
}

func (a *API) confirmX402Receipt(ctx context.Context, rt *chainRuntime, devnet bool, p store.X402Payment, leaf, hash common.Hash) bool {
	fetch := read.MinedWithHeads
	if devnet {
		fetch = read.Mined
	}
	mined, err := fetch(ctx, rt.rpc, hash)
	if err != nil || mined.Receipt == nil || mined.Header == nil ||
		mined.Header.Number.Uint64() < p.AuthorizedBlock || !mined.Tx.ChainId().IsUint64() ||
		mined.Tx.ChainId().Uint64() != p.ChainID || mined.Header.Time > p.Expiry ||
		!observe.IsFinal(core.ChainID(p.ChainID), mined.Header.Number.Uint64(), mined.Latest, mined.Finalized) ||
		!matchesX402Receipt(p, leaf, mined.Receipt) {
		return false
	}
	if err := a.store.ConfirmX402Settlement(ctx, p.ID, hash.Hex(), mined.Header.Number.Uint64(), a.clock().UnixMilli()); err != nil {
		logCause("x402 confirm settlement", err)
		return false
	}
	a.notifyX402()
	return true
}

func matchesX402Receipt(p store.X402Payment, leaf common.Hash, receipt *types.Receipt) bool {
	if receipt.Status != types.ReceiptStatusSuccessful {
		return false
	}
	manager := addressTopic(registry.FrameworkAddress(registry.DelegationManager).Checksum())
	redeemers := x402Redeemers(p)
	units, err := core.ParseUnits(p.Amount)
	if err != nil {
		return false
	}
	amount := common.BytesToHash(units.BigInt().Bytes())
	token, owner, payTo := common.HexToAddress(p.Asset), addressTopic(p.Delegator), addressTopic(p.PayTo)
	var spent, transferred bool
	for _, entry := range receipt.Logs {
		if entry == nil || entry.Removed || entry.TxHash != receipt.TxHash || entry.BlockHash != receipt.BlockHash {
			continue
		}
		switch {
		case entry.Address == x402LeafEnforcer() && len(entry.Topics) == 4:
			if entry.Topics[0] == x402LeafSpentTopic && entry.Topics[1] == manager && slices.Contains(redeemers, entry.Topics[2]) && entry.Topics[3] == leaf &&
				len(entry.Data) == 64 && common.BytesToHash(entry.Data[:32]) == amount && common.BytesToHash(entry.Data[32:]) == amount {
				spent = true
			}
		case entry.Address == token && len(entry.Topics) == 3:
			if entry.Topics[0] == x402TransferTopic && entry.Topics[1] == owner && entry.Topics[2] == payTo &&
				len(entry.Data) == 32 && common.BytesToHash(entry.Data) == amount {
				transferred = true
			}
		}
	}
	return spent && transferred
}
