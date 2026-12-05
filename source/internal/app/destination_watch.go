package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
	"accesslayer/internal/xchain"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func (a *API) destinationCall(ctx context.Context, dest uint64, method string, args ...any) (json.RawMessage, error) {
	return a.destinationCallWithPurpose(ctx, dest, egress.PurposeRPC, method, args...)
}

func (a *API) destinationSimCall(ctx context.Context, dest uint64, method string, args ...any) (json.RawMessage, error) {
	return a.destinationCallWithPurpose(ctx, dest, egress.PurposeSim, method, args...)
}

func (a *API) destinationCallWithPurpose(ctx context.Context, dest uint64, purpose egress.Purpose, method string, args ...any) (json.RawMessage, error) {
	client, closeClient, err := a.openDestinationRPCWithPurpose(ctx, dest, purpose)
	if err != nil {
		return nil, err
	}
	defer closeClient()
	return client.Call(ctx, method, args...)
}

func (a *API) openDestinationRPC(ctx context.Context, dest uint64) (*rpc.Client, func(), error) {
	return a.openDestinationRPCWithPurpose(ctx, dest, egress.PurposeRPC)
}

func (a *API) openDestinationRPCWithPurpose(ctx context.Context, dest uint64, purpose egress.Purpose) (*rpc.Client, func(), error) {
	chain := core.ChainID(dest)
	if !chain.IsL2() {
		return nil, nil, fmt.Errorf("unknown destination")
	}
	if err := a.requireStore(); err != nil {
		return nil, nil, err
	}
	// Only the RPC that the user selected for the chain is read (DA-13); there is no
	// built-in endpoint. eth_chainId below must match the chain.
	p, err := a.store.ChainProfile(ctx, chain)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, chainProfileMissing(chain)
	}
	if err != nil {
		return nil, nil, err
	}
	u, err := a.loadChainURL(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	defer secrets.Wipe(u)
	if len(u) == 0 {
		return nil, nil, chainProfileMissing(chain)
	}
	rawURL, label := string(u), p.SafeOrigin+" "+chain.Name()
	// The Tor address comes from the Tor route at the time of use (tor_route.go).
	tor, err := a.torForRPC(ctx, a.snapshotAtUse(ctx), rawURL)
	if err != nil {
		return nil, nil, err
	}
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{RawURL: rawURL, DestinationLabel: label, Journal: a.journal, TorSOCKS: tor}, purpose)
	if err != nil {
		return nil, nil, err
	}

	c, err := rpc.New(ep)
	if err != nil {
		ep.Close()
		return nil, nil, err
	}
	raw, err := c.Call(ctx, "eth_chainId")
	if err != nil {
		ep.Close()
		return nil, nil, err
	}
	var chainHex string
	if json.Unmarshal(raw, &chainHex) != nil {
		ep.Close()
		return nil, nil, fmt.Errorf("destination chain response")
	}
	id, ok := new(big.Int).SetString(trim0x(chainHex), 16)
	if !ok || !id.IsUint64() || id.Uint64() != dest {
		ep.Close()
		return nil, nil, fmt.Errorf("destination chain mismatch")
	}
	return c, func() { ep.Close() }, nil
}

// chainProfileMissing is the error of a chain without a selected RPC profile. Only the user
// can add one, so the model is told to say so rather than retry or guess another cause.
func chainProfileMissing(chain core.ChainID) error {
	return turn.RecoverableError{Code: "chain_profile_missing", Retry: turn.RetryNever,
		Data: "Verity has no RPC for " + chain.Name() + ". Tell the user to add one in Settings > Network, then ask again. Do not retry."}
}

// destinationUSDC returns Circle's USDC on an L2 test network from its token list.
func destinationUSDC(dest uint64) (core.Address, bool) {
	reg, err := registry.Load(core.ChainID(dest))
	if err != nil {
		return core.Address{}, false
	}
	tok, ok := reg.BySymbol("USDC")
	return tok.Address, ok
}

func mustDestinationAddress(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

func (a *API) destinationTokenBalance(ctx context.Context, dest uint64, owner core.Address) (*big.Int, error) {
	token, ok := destinationUSDC(dest)
	if !ok {
		return nil, fmt.Errorf("unknown destination token")
	}
	data := append([]byte{0x70, 0xa0, 0x82, 0x31}, append(make([]byte, 12), owner[:]...)...)
	raw, err := a.destinationCall(ctx, dest, "eth_call", map[string]string{"to": token.LowerHex(), "data": hexutil.Encode(data)}, "latest")
	if err != nil {
		return nil, err
	}
	var q string
	if json.Unmarshal(raw, &q) != nil {
		return nil, fmt.Errorf("destination token balance response")
	}
	n, ok := new(big.Int).SetString(trim0x(q), 16)
	if !ok {
		return nil, fmt.Errorf("destination token balance response")
	}
	return n, nil
}

func trim0x(s string) string {
	if len(s) > 2 && s[:2] == "0x" {
		return s[2:]
	}
	return s
}

func (a *API) destinationBalance(ctx context.Context, dest uint64, owner core.Address) (*big.Int, error) {
	raw, err := a.destinationCall(ctx, dest, "eth_getBalance", owner.LowerHex(), "latest")
	if err != nil {
		return nil, err
	}
	var q string
	if json.Unmarshal(raw, &q) != nil {
		return nil, fmt.Errorf("destination balance response")
	}
	n, ok := new(big.Int).SetString(trim0x(q), 16)
	if !ok {
		return nil, fmt.Errorf("destination balance response")
	}
	return n, nil
}

func (a *API) watchBridgeDestinations(ctx context.Context, owner core.Address) error {
	rows, err := a.store.BridgeHistory(ctx, owner.Checksum())
	if err != nil {
		return err
	}
	// pending groups the transfers that no receipt can settle by destination and asset, oldest
	// first (BridgeHistory lists the newest first).
	type group struct {
		dest  uint64
		asset string
	}
	pending := map[group][]store.BridgeTransfer{}
	var order []group
	for k := len(rows) - 1; k >= 0; k-- {
		r := rows[k]
		if r.Status != "sent" && r.Status != "in_flight" && r.Status != "attested" && r.Status != "forwarded" && r.Status != "delayed" {
			continue
		}
		if r.DestHash != "" {
			a.watchDepositReceipt(ctx, r)
			continue
		}
		g := group{r.DestChain, r.Asset}
		if _, seen := pending[g]; !seen {
			order = append(order, g)
		}
		pending[g] = append(pending[g], r)
	}
	for _, g := range order {
		a.watchByBalance(ctx, owner, pending[g])
	}
	return nil
}

// watchDepositReceipt settles a deposit to Base or OP Sepolia from the receipt of its L2
// deposit transaction: arrived when the L2 messenger relayed it, relay_failed when the relay
// failed, and failed when the deposit transaction reverted.
func (a *API) watchDepositReceipt(ctx context.Context, r store.BridgeTransfer) {
	next := a.bridgeWaitStatus(r, "in_flight")
	raw, err := a.destinationCall(ctx, r.DestChain, "eth_getTransactionReceipt", r.DestHash)
	if err != nil {
		return
	}
	var rc *struct {
		Status string `json:"status"`
		Logs   []struct {
			Address core.Address `json:"address"`
			Topics  []string     `json:"topics"`
		} `json:"logs"`
	}
	if json.Unmarshal(raw, &rc) == nil && rc != nil {
		switch rc.Status {
		case "0x0":
			next = "failed"
		case "0x1":
			var logs []xchain.Log
			for _, l := range rc.Logs {
				var topics [][32]byte
				for _, t := range l.Topics {
					b, e := hexutil.Decode(t)
					if e != nil || len(b) != 32 {
						return
					}
					topics = append(topics, [32]byte(b))
				}
				logs = append(logs, xchain.Log{Address: l.Address, Topics: topics})
			}
			if outcome := xchain.RelayOutcome(logs); outcome != "" {
				next = outcome
			}
		}
	}
	if next != r.Status {
		_, _ = a.store.UpdateBridge(ctx, r.Operation, r.Status, next, r.Hash, r.SentAtMS)
	}
}

// watchByBalance settles the transfers of one destination and asset that no receipt can
// settle (Arbitrum retryables and Circle transfers) from the destination balance. It counts
// them in the order they were sent: the k-th transfer arrived when the balance reaches the
// oldest transfer's starting balance plus the first k amounts, so one arrival never settles
// two transfers. A Circle transfer also needs Circle to report it forwarded. shortcut: funds
// from anyone else, or spending on the destination, still move the balance; reading the
// retryable ticket and Circle's mint transaction would remove that.
func (a *API) watchByBalance(ctx context.Context, owner core.Address, transfers []store.BridgeTransfer) {
	first := transfers[0]
	base, ok := new(big.Int).SetString(first.BalanceBefore, 10)
	if !ok {
		return
	}
	var balance *big.Int
	var err error
	if first.Asset == "USDC" {
		balance, err = a.destinationTokenBalance(ctx, first.DestChain, owner)
	} else {
		balance, err = a.destinationBalance(ctx, first.DestChain, owner)
	}
	if err != nil {
		return
	}
	want := new(big.Int).Set(base)
	for _, r := range transfers {
		amount, ok := new(big.Int).SetString(r.Amount, 10)
		if r.Asset == "USDC" && r.MinReceive != "" {
			amount, ok = new(big.Int).SetString(r.MinReceive, 10)
		}
		if !ok {
			return
		}
		want.Add(want, amount)
		next := a.bridgeWaitStatus(r, "in_flight")
		forwarded := r.Asset != "USDC"
		if r.Asset == "USDC" && r.Hash != "" {
			if s, statusErr := a.cctpMessageStatus(ctx, r.Hash); statusErr == nil && s != "" {
				forwarded = s == "forwarded"
				if s != "in_flight" {
					next = s
				}
			}
		}
		if forwarded && balance.Cmp(want) >= 0 {
			next = "arrived"
		}
		if next != r.Status {
			if moved, err := a.store.UpdateBridge(ctx, r.Operation, r.Status, next, r.Hash, r.SentAtMS); err == nil && moved && next == "arrived" {
				a.recordBridgeArrived(ctx, r)
			}
		}
	}
}

// bridgeWaitStatus returns delayed once a transfer has waited longer than its route
// usually takes, and fallback before that.
func (a *API) bridgeWaitStatus(r store.BridgeTransfer, fallback string) string {
	limit := 30 * time.Minute
	if r.Asset == "USDC" {
		limit = 60 * time.Minute
	}
	if r.SentAtMS > 0 && a.now().Sub(time.UnixMilli(r.SentAtMS)) >= limit {
		return "delayed"
	}
	return fallback
}

// recordBridgeArrived records bridge_arrived in the conversation of the call draft that sent
// the transfer (review section 1.8). A transfer from the Wallet view has no draft and no
// conversation, so it records nothing. The call action of a draft has the draft's ID.
func (a *API) recordBridgeArrived(ctx context.Context, r store.BridgeTransfer) {
	if a.executionStore == nil {
		return
	}
	id, err := a.executionStore.CallActionForOperation(ctx, r.Operation)
	if err != nil {
		return
	}
	d, err := a.store.GetDraft(ctx, id)
	if err != nil {
		return
	}
	a.recordEvent(ctx, appEvent{conversationID: d.ConversationID, subject: id,
		facts: eventFacts{kind: store.EventBridgeArrived, ref: draftRef(d.Ref), detail: core.ChainID(r.DestChain).Name()}})
}
