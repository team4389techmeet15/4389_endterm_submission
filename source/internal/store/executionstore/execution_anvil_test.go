package executionstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"os"
	"testing"
	"time"

	"accesslayer/internal/store"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/relay"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/permission"
	"accesslayer/internal/record"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestExecutionAnvilSettlesWalletFeeEdit(t *testing.T) {
	url := os.Getenv("AL_EXECUTION_ANVIL_RPC")
	if url == "" {
		t.Skip("set AL_EXECUTION_ANVIL_RPC to loopback Anvil with the registry fixture tokens deployed")
	}
	ctx := t.Context()
	st, err := openTestStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	config := egress.RPCEndpointConfig{RawURL: url, Journal: anvilTestJournal{st}}
	readEndpoint, err := egress.NewRPCEndpointWithPurpose(config, egress.PurposeRPC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { readEndpoint.Close() })
	helperURL := os.Getenv("AL_EXECUTION_ANVIL_HELPER")
	simConfig := config
	if helperURL != "" {
		simConfig.RawURL = helperURL
	}
	simEndpoint, err := egress.NewRPCEndpointWithPurpose(simConfig, egress.PurposeSim)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { simEndpoint.Close() })
	if readEndpoint.Class() != egress.ClassLoopbackHTTP {
		t.Fatal("Anvil test requires a loopback endpoint")
	}

	caller, err := rpc.New(readEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(caller, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	anvilConfig := sim.AnvilConfig{ChainID: core.Anvil, AnvilEndpoint: simEndpoint}
	if helperURL != "" {
		forkRelay := relay.Start()
		t.Cleanup(func() { _ = forkRelay.Close() })
		if !forkRelay.Available() {
			t.Fatal("simulation relay unavailable")
		}
		upstream, err := egress.NewRPCEndpointWithPurpose(config, egress.PurposeSim)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { upstream.Close() })
		anvilConfig.Relay, anvilConfig.UpstreamSimEndpoint = forkRelay, upstream
	}
	simulator, err := sim.NewAnvilSimulator(anvilConfig)
	if err != nil {
		t.Fatal(err)
	}
	observer, err := observe.New(caller)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := execution.Coordinator{Store: st, Reader: reader, Registry: reg, Simulator: simulator, Observer: observer}

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	from := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	anvilFundAccount(t, url, from)
	to := core.Address{0x12, 0x34}
	payment := chain.Payment{
		ChainID: core.Anvil, From: from, To: to, Asset: "ETH", Amount: core.UnitsFromUint64(1_000_000), Decimals: 18,
	}
	rec, err := record.New(record.Identity{ID: "payment", PlanID: "plan", ThreadID: "thread", TurnID: "turn"})
	if err != nil {
		t.Fatal(err)
	}
	rec, err = rec.Propose(payment)
	if err != nil {
		t.Fatal(err)
	}
	seedExecutionDraft(t, st, "payment", [32]byte{1})
	member := execution.Member{Record: rec.Snapshot(), Evidence: [32]byte{1}, IntentID: "payment"}
	review, err := coordinator.Prepare(ctx, []execution.Member{member}, core.UnitsFromUint64(1e16), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := coordinator.ConfirmReview(ctx, review.ID, [32]byte{2}, time.Now()); !errors.Is(err, execution.ErrReviewChanged) {
		t.Fatalf("confirmation with changed risk hash: %v", err)
	}
	if err := coordinator.ConfirmReview(ctx, review.ID, review.RiskHash(), time.Now()); err != nil {
		t.Fatal(err)
	}
	wallet := &permission.Wallet{Connected: true, Account: from, ChainID: core.Anvil}
	evidence := func(_ context.Context, m execution.Member) ([32]byte, error) { return m.Evidence, nil }
	dispatch, err := coordinator.BeginDispatch(ctx, review.ID, wallet, evidence, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	sign, batch, err := dispatch.WalletCalls()
	if err != nil || sign == nil || batch != nil {
		t.Fatalf("unexpected wallet operation: %v %v %v", sign, batch, err)
	}

	// A test-only wallet signs a fee edit while preserving every payload byte.
	chainID := big.NewInt(int64(core.Anvil))
	recipient := common.Address(to)
	walletTx, err := types.SignNewTx(key, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{
		ChainID: chainID, Nonce: review.Nonce, To: &recipient, Value: sign.ValueWei.BigInt(),
		Data: sign.Data, Gas: review.Quote.GasLimit,
		GasFeeCap: big.NewInt(5_000_000_000), GasTipCap: big.NewInt(1_000_000_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := walletTx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	broadcastEndpoint, err := egress.NewRPCEndpointWithPurpose(config, egress.PurposeBroadcast)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broadcastEndpoint.Close() })
	broadcast, err := rpc.NewBroadcast(broadcastEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := broadcast.SendRawTransaction(ctx, hexutil.Encode(raw))
	if err != nil || hash != walletTx.Hash().Hex() {
		t.Fatalf("wallet broadcast returned %s: %v", hash, err)
	}
	if helperURL != "" {
		t.Log("isolated Anvil fork used for review and dispatch recheck")
	}
	if err := coordinator.RememberWalletHash(ctx, review.ID, [32]byte(walletTx.Hash())); err != nil {
		t.Fatal(err)
	}
	var receipt *execution.Receipt
	for range 40 {
		receipt, err = coordinator.Track(ctx, review.ID, time.Now())
		if err != nil || receipt != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil || receipt == nil {
		t.Fatalf("tracking: %+v, %v", receipt, err)
	}
	if !receipt.Observation.FeeEdited || receipt.Observation.ActualFeeWei.IsZero() ||
		receipt.Observation.Status != observe.Succeeded || len(receipt.LogFindings) != 0 {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	var n int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger WHERE record_id = ?`, "payment").Scan(&n); err != nil || n != 1 {
		t.Fatalf("ledger count: %d, %v", n, err)
	}
	if known, err := st.KnownReceiptTxHash(ctx, walletTx.Hash().Hex()); err != nil || !known {
		t.Fatalf("settled receipt was not recognized: %v, %v", known, err)
	}
	t.Logf("settled one payment with edited gas fee (quote %s wei, signed cap %s wei, actual fee %s wei)",
		review.Quote.MaxFee, receipt.Observation.FeeCap, receipt.Observation.ActualFeeWei)
}

func anvilFundAccount(t *testing.T, url string, address core.Address) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "anvil_setBalance",
		"params": []string{address.Checksum(), "0xde0b6b3a7640000"},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var result struct {
		Error json.RawMessage
	}
	if err := json.NewDecoder(res.Body).Decode(&result); err != nil || len(result.Error) != 0 || res.StatusCode != http.StatusOK {
		t.Fatalf("funding returned HTTP %d, %s: %v", res.StatusCode, result.Error, err)
	}
}

type anvilTestJournal struct{ store *Store }

func (j anvilTestJournal) BeginEgressAttempt(ctx context.Context, r egress.AttemptRecord) error {
	return j.store.RecordEgressStart(ctx, store.EgressAttempt{
		AttemptID: r.AttemptID, Purpose: store.EgressPurpose(r.Purpose),
		DestinationLabel: r.DestinationLabel, StartedAtMs: r.StartedAtMs,
		CorrelationID: r.CorrelationID,
	})
}

func (j anvilTestJournal) FinishEgressAttempt(ctx context.Context, id string, outcome egress.Outcome, now int64) error {
	return j.store.FinishEgressAttempt(ctx, id, store.EgressOutcome(outcome), now)
}
