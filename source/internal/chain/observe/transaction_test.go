package observe

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"math/big"
	"testing"
	"time"

	"accesslayer/internal/attempt"
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/track"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type fnCaller func(ctx context.Context, method string, args ...any) (json.RawMessage, error)

func (f fnCaller) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	return f(ctx, method, args...)
}

func makeKey(t *testing.T, seed string) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.ToECDSA(crypto.Keccak256([]byte(seed)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func makeBlockWithTx(t *testing.T, num uint64, extra string, tx *types.Transaction, status, gasUsed, effGasPrice uint64) (common.Hash, json.RawMessage, json.RawMessage, json.RawMessage) {
	t.Helper()
	rec := &types.Receipt{
		Type:              tx.Type(),
		Status:            status,
		CumulativeGasUsed: gasUsed,
		GasUsed:           gasUsed,
		TxHash:            tx.Hash(),
		BlockNumber:       new(big.Int).SetUint64(num),
		TransactionIndex:  0,
		EffectiveGasPrice: new(big.Int).SetUint64(effGasPrice),
		Logs:              []*types.Log{},
	}
	h := &types.Header{
		Number:      new(big.Int).SetUint64(num),
		Difficulty:  big.NewInt(0),
		Extra:       []byte(extra),
		GasUsed:     rec.CumulativeGasUsed,
		TxHash:      read.TransactionsRoot(types.Transactions{tx}),
		ReceiptHash: read.ReceiptsRoot(types.Receipts{rec}),
	}
	hash := h.Hash()
	rec.BlockHash = hash
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["hash"] = hash.Hex()
	txRaw := marshalMinedTx(t, tx, num, hash, "")
	m["transactions"] = []json.RawMessage{txRaw}
	blockRaw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	recRaw, err := rec.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	recsRaw, err := json.Marshal([]json.RawMessage{recRaw})
	if err != nil {
		t.Fatal(err)
	}
	return hash, blockRaw, recRaw, recsRaw
}

func makeHeader(t *testing.T, num uint64, extra string) (common.Hash, json.RawMessage) {
	t.Helper()
	h := &types.Header{
		Number:     new(big.Int).SetUint64(num),
		Difficulty: big.NewInt(0),
		Extra:      []byte(extra),
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	hash := h.Hash()
	m["hash"] = hash.Hex()
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return hash, out
}

func makeSignedTx(t *testing.T, k *ecdsa.PrivateKey, chainID core.ChainID, nonce uint64, to common.Address, value uint64, data []byte, gas uint64, feeCap, tipCap uint64) *types.Transaction {
	t.Helper()
	tx, err := types.SignNewTx(k, types.LatestSignerForChainID(new(big.Int).SetUint64(uint64(chainID))), &types.DynamicFeeTx{
		ChainID:   new(big.Int).SetUint64(uint64(chainID)),
		Nonce:     nonce,
		GasTipCap: new(big.Int).SetUint64(tipCap),
		GasFeeCap: new(big.Int).SetUint64(feeCap),
		Gas:       gas,
		To:        &to,
		Value:     new(big.Int).SetUint64(value),
		Data:      data,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func marshalMinedTx(t *testing.T, tx *types.Transaction, blockNum uint64, blockHash common.Hash, overrideFrom string) json.RawMessage {
	t.Helper()
	raw, err := tx.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if blockHash != (common.Hash{}) {
		m["blockHash"] = blockHash.Hex()
		m["blockNumber"] = hexutil.EncodeUint64(blockNum)
		m["transactionIndex"] = "0x0"
	}
	if overrideFrom != "" {
		m["from"] = overrideFrom
	}
	out, _ := json.Marshal(m)
	return out
}

func makeReceiptJSON(t *testing.T, txHash, blockHash common.Hash, blockNum, status, gasUsed, effGasPrice uint64) json.RawMessage {
	t.Helper()
	bloom, _ := json.Marshal(types.Bloom{})
	return json.RawMessage(`{"status":"` + hexutil.EncodeUint64(status) +
		`","cumulativeGasUsed":"` + hexutil.EncodeUint64(gasUsed) +
		`","logsBloom":` + string(bloom) +
		`,"blockNumber":"` + hexutil.EncodeUint64(blockNum) +
		`","blockHash":"` + blockHash.Hex() +
		`","transactionHash":"` + txHash.Hex() +
		`","gasUsed":"` + hexutil.EncodeUint64(gasUsed) +
		`","effectiveGasPrice":"` + hexutil.EncodeUint64(effGasPrice) +
		`","logs":[]}`)
}

func TestObservePendingAndMinedFeeEditsSettleCleanly(t *testing.T) {
	k := makeKey(t, "observe-fee-edit-key")
	from := core.Address(crypto.PubkeyToAddress(k.PublicKey))
	to := common.HexToAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")

	payload := chain.Payload{
		ChainID: core.Sepolia,
		From:    from,
		To:      core.Address(to),
		Value:   core.UnitsFromUint64(5000000),
	}
	expected := track.Expected{Payload: payload}

	// Quoted review bounds vs user-edited higher fees in MetaMask.
	quote := &FeeQuote{
		GasLimit:    21000,
		MaxFee:      core.UnitsFromUint64(20_000_000_000), // 20 gwei
		PriorityFee: core.UnitsFromUint64(1_000_000_000),  // 1 gwei
	}
	// User raised GasLimit -> 30000, FeeCap -> 50 gwei, TipCap -> 5 gwei!
	signedTx := makeSignedTx(t, k, core.Sepolia, 9, to, 5000000, nil, 30000, 50_000_000_000, 5_000_000_000)
	txHash := [32]byte(signedTx.Hash())

	// 1. Pending observation MUST populate GasLimit, FeeCap, TipCap, FeeEdited=true, FeeAboveEstimate=true!
	pendingRaw, _ := signedTx.MarshalJSON()
	pendingObs, err := New(fnCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0xaa36a7"`), nil
		case "eth_getTransactionByHash":
			return pendingRaw, nil
		case "eth_getTransactionReceipt":
			return json.RawMessage("null"), nil
		}
		return nil, errors.New("unexpected " + method)
	}))
	if err != nil {
		t.Fatal(err)
	}
	gotPending, err := pendingObs.Observe(context.Background(), expected, txHash, quote)
	if err != nil {
		t.Fatalf("Observe(pending fee-edited) failed: %v", err)
	}
	if gotPending.Status != Pending ||
		gotPending.GasLimit != 30000 || gotPending.SignedGasLimit != 30000 ||
		gotPending.FeeCap != core.UnitsFromUint64(50_000_000_000) ||
		gotPending.SignedFeeCap != core.UnitsFromUint64(50_000_000_000) ||
		gotPending.TipCap != core.UnitsFromUint64(5_000_000_000) ||
		gotPending.SignedTipCap != core.UnitsFromUint64(5_000_000_000) ||
		!gotPending.FeeEdited || !gotPending.FeeAboveEstimate || gotPending.Nonce != 9 {
		t.Fatalf("pending fee-edited observation missing fields: %+v", gotPending)
	}

	// 2. Mined observation with user-edited gas fees MUST NEVER reject and MUST settle cleanly!
	bh100, hdr100, recRaw, recs100 := makeBlockWithTx(t, 100, "blk100", signedTx, 1, 21000, 35_000_000_000)
	_, hdrLatest := makeHeader(t, 102, "blk102")
	minedRaw := marshalMinedTx(t, signedTx, 100, bh100, "")

	minedObs, _ := New(fnCaller(func(_ context.Context, method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0xaa36a7"`), nil
		case "eth_getTransactionByHash":
			return minedRaw, nil
		case "eth_getTransactionReceipt":
			return recRaw, nil
		case "eth_getBlockReceipts":
			return recs100, nil
		case "eth_getBlockByNumber":
			switch args[0] {
			case "0x64":
				return hdr100, nil
			case "latest":
				return hdrLatest, nil
			case "finalized":
				return hdr100, nil
			}
		}
		return nil, errors.New("unexpected " + method)
	}))
	gotMined, err := minedObs.Observe(context.Background(), expected, txHash, quote)
	if err != nil {
		t.Fatalf("Observe(mined fee-edited) rejected valid tx: %v", err)
	}
	wantActualFee := core.UnitsFromUint64(21000 * 35_000_000_000)
	if gotMined.Status != Succeeded ||
		!gotMined.FeeEdited || !gotMined.FeeAboveEstimate ||
		gotMined.SignedGasLimit != 30000 ||
		gotMined.SignedFeeCap != core.UnitsFromUint64(50_000_000_000) ||
		gotMined.SignedTipCap != core.UnitsFromUint64(5_000_000_000) ||
		gotMined.EffectiveGasPrice != core.UnitsFromUint64(35_000_000_000) ||
		gotMined.ActualFeeWei != wantActualFee ||
		gotMined.Finality != track.Final || !gotMined.Finalized {
		t.Fatalf("mined fee-edited observation unexpected: %+v", gotMined)
	}

	// 3. Reconcile settles the fee-edited transaction cleanly to attempt.Final!
	dec := Reconcile(ReconcileInput{
		State:           attempt.Submitted,
		CurrentTxHash:   txHash,
		NonceAtApproval: 9,
		Profile:         track.ProfileForChain(core.Sepolia),
		Obs:             &gotMined,
	})
	if dec.Action != ActionSettle || dec.NextState != attempt.Final || !dec.FeeEdited || dec.ActualFeeWei != wantActualFee {
		t.Fatalf("Reconcile(fee-edited mined) = %+v, want ActionSettle -> Final", dec)
	}
}

func TestObserveValidationSeamGaps(t *testing.T) {
	k := makeKey(t, "observe-seam-key-1")
	kWrong := makeKey(t, "observe-seam-key-wrong")
	from := core.Address(crypto.PubkeyToAddress(k.PublicKey))
	to := common.HexToAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")

	payload := chain.Payload{
		ChainID: core.Anvil,
		From:    from,
		To:      core.Address(to),
		Value:   core.UnitsFromUint64(100),
	}
	expected := track.Expected{Payload: payload}

	goodTx := makeSignedTx(t, k, core.Anvil, 1, to, 100, nil, 21000, 10, 1)
	wrongSignerTx := makeSignedTx(t, kWrong, core.Anvil, 1, to, 100, nil, 21000, 10, 1)
	bh12Wrong, hdr12Wrong, rec12Wrong, recs12Wrong := makeBlockWithTx(t, 12, "blk12-wrong", wrongSignerTx, 1, 21000, 5)
	bh12, hdr12, rec12, recs12 := makeBlockWithTx(t, 12, "blk12", goodTx, 1, 21000, 5)
	bh12Rev, hdr12Rev, rec12Rev, recs12Rev := makeBlockWithTx(t, 12, "blk12-rev", goodTx, 0, 21000, 7)
	_, hdr12Reorg := makeHeader(t, 12, "blk12-reorged")

	// 1. Wrong ECDSA signer even when RPC spoofs "from" -> ErrMismatch + track.ErrPostSignMismatch!
	spoofedRaw := marshalMinedTx(t, wrongSignerTx, 12, bh12Wrong, from.Checksum())
	obs, _ := New(fnCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionByHash":
			return spoofedRaw, nil
		case "eth_getTransactionReceipt":
			return rec12Wrong, nil
		case "eth_getBlockReceipts":
			return recs12Wrong, nil
		case "eth_getBlockByNumber":
			return hdr12Wrong, nil
		}
		return nil, errors.New("unexpected " + method)
	}))
	if _, err := obs.Observe(context.Background(), expected, [32]byte(wrongSignerTx.Hash()), nil); !errors.Is(err, ErrMismatch) || !errors.Is(err, track.ErrPostSignMismatch) {
		t.Fatalf("wrong ECDSA signer err = %v, want ErrMismatch + ErrPostSignMismatch", err)
	}

	// 2. Wrong fields (value changed) -> ErrMismatch.
	changedPayload := expected
	changedPayload.Payload.Value = core.UnitsFromUint64(101)
	obsGood, _ := New(fnCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionByHash":
			return marshalMinedTx(t, goodTx, 12, bh12, ""), nil
		case "eth_getTransactionReceipt":
			return rec12, nil
		case "eth_getBlockReceipts":
			return recs12, nil
		case "eth_getBlockByNumber":
			return hdr12, nil
		}
		return nil, errors.New("unexpected " + method)
	}))
	if _, err := obsGood.Observe(context.Background(), changedPayload, [32]byte(goodTx.Hash()), nil); !errors.Is(err, ErrMismatch) {
		t.Fatalf("wrong value err = %v, want ErrMismatch", err)
	}

	// 3. Receipt mismatch (receipt names different txHash) -> ErrInvalid.
	obsBadRec, _ := New(fnCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionByHash":
			return marshalMinedTx(t, goodTx, 12, bh12, ""), nil
		case "eth_getTransactionReceipt":
			return makeReceiptJSON(t, common.Hash{0xde}, bh12, 12, 1, 21000, 5), nil
		case "eth_getBlockReceipts":
			return recs12, nil
		case "eth_getBlockByNumber":
			return hdr12, nil
		}
		return nil, errors.New("unexpected " + method)
	}))
	if _, err := obsBadRec.Observe(context.Background(), expected, [32]byte(goodTx.Hash()), nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("receipt mismatch err = %v, want ErrInvalid", err)
	}

	// 4. Reverted status (0x0) -> Status == Reverted with fee preserved.
	obsRev, _ := New(fnCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionByHash":
			return marshalMinedTx(t, goodTx, 12, bh12Rev, ""), nil
		case "eth_getTransactionReceipt":
			return rec12Rev, nil
		case "eth_getBlockReceipts":
			return recs12Rev, nil
		case "eth_getBlockByNumber":
			return hdr12Rev, nil
		}
		return nil, errors.New("unexpected " + method)
	}))
	revGot, err := obsRev.Observe(context.Background(), expected, [32]byte(goodTx.Hash()), nil)
	if err != nil || revGot.Status != Reverted || revGot.ActualFeeWei != core.UnitsFromUint64(21000*7) {
		t.Fatalf("reverted obs = %+v, %v", revGot, err)
	}

	// 5. Reorg: canonical header at block 12 has a different hash -> ErrReorg!
	obsReorg, _ := New(fnCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionByHash":
			return marshalMinedTx(t, goodTx, 12, bh12, ""), nil
		case "eth_getTransactionReceipt":
			return rec12, nil
		case "eth_getBlockReceipts":
			return recs12, nil
		case "eth_getBlockByNumber":
			return hdr12Reorg, nil
		}
		return nil, errors.New("unexpected " + method)
	}))
	if _, err := obsReorg.Observe(context.Background(), expected, [32]byte(goodTx.Hash()), nil); !errors.Is(err, ErrReorg) {
		t.Fatalf("reorg err = %v, want ErrReorg", err)
	}

	// 6. Type-4 batch tx through Observe: registered delegator passes, foreign delegator fails!
	delegator := common.Address(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
	makeType4 := func(targetDelegator common.Address) *types.Transaction {
		var a types.SetCodeAuthorization
		_ = json.Unmarshal([]byte(`{"chainId":"0x7a69","address":"`+targetDelegator.Hex()+`","nonce":"0x2","yParity":"0x0","r":"0x0","s":"0x0"}`), &a)
		a, _ = types.SignSetCode(k, a)
		list, _ := json.Marshal([]types.SetCodeAuthorization{a})
		fromCommon := common.Address(from)
		js := `{"type":"0x4","chainId":"0x7a69","nonce":"0x1","maxPriorityFeePerGas":"0x1","maxFeePerGas":"0xa","gas":"0x186a0",` +
			`"to":"` + fromCommon.Hex() + `","value":"0x0","input":"0xe9ae5c53","accessList":[],"authorizationList":` + string(list) + `,` +
			`"v":"0x0","r":"0x0","s":"0x0","yParity":"0x0"}`
		var tx types.Transaction
		_ = tx.UnmarshalJSON([]byte(js))
		s, _ := types.SignTx(&tx, types.LatestSignerForChainID(big.NewInt(31337)), k)
		return s
	}
	batchExp := track.Expected{
		Payload: chain.Payload{
			ChainID: core.Anvil,
			From:    from,
			To:      from,
			Value:   core.ZeroUnits(),
			Data:    []byte{0xe9, 0xae, 0x5c, 0x53},
		},
		AllowType4Batch: true,
	}
	goodBatch := makeType4(delegator)
	badBatch := makeType4(common.HexToAddress("0x14dC79964da2C08b23698B3D3cc7Ca32193d9955"))
	obsBatchGood, _ := New(fnCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionByHash":
			raw, _ := goodBatch.MarshalJSON()
			return raw, nil
		case "eth_getTransactionReceipt":
			return json.RawMessage("null"), nil
		}
		return nil, errors.New("unexpected " + method)
	}))
	if got, err := obsBatchGood.Observe(context.Background(), batchExp, [32]byte(goodBatch.Hash()), nil); err != nil || got.Status != Pending || got.TxType != types.SetCodeTxType {
		t.Fatalf("valid type-4 batch Observe = %+v, %v", got, err)
	}
	obsBatchBad, _ := New(fnCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionByHash":
			raw, _ := badBatch.MarshalJSON()
			return raw, nil
		case "eth_getTransactionReceipt":
			return json.RawMessage("null"), nil
		}
		return nil, errors.New("unexpected " + method)
	}))
	if _, err := obsBatchBad.Observe(context.Background(), batchExp, [32]byte(badBatch.Hash()), nil); !errors.Is(err, ErrMismatch) {
		t.Fatalf("foreign delegator type-4 Observe err = %v, want ErrMismatch", err)
	}
}

func TestReconcileLineageARules(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	txHash := [32]byte{0x44}
	sepolia := track.ProfileForChain(core.Sepolia)

	// 1. notTheApprovals: first-seen tx with nonce < NonceAtApproval -> unbind + ErrUnapprovedTransaction!
	dec := Reconcile(ReconcileInput{
		State:           attempt.Submitted,
		CurrentTxHash:   txHash,
		NonceAtApproval: 10,
		ObservedNonce:   nil,
		Profile:         sepolia,
		Obs:             &Observation{Status: Pending, TxHash: txHash, Nonce: 9},
	})
	if dec.Action != ActionUnbindUnapproved || !errors.Is(dec.Err, ErrUnapprovedTransaction) || !dec.ClearTxHash || dec.UnapprovedNonce != 9 {
		t.Fatalf("notTheApprovals = %+v", dec)
	}

	// 2. revive: Dropped with mined receipt -> ActionRevive to Submitted; pending-only -> ActionNoop!
	dec = Reconcile(ReconcileInput{
		State:           attempt.Dropped,
		CurrentTxHash:   txHash,
		NonceAtApproval: 10,
		Profile:         sepolia,
		Obs:             &Observation{Status: Succeeded, TxHash: txHash, Nonce: 10, BlockNumber: 50},
	})
	if dec.Action != ActionRevive || dec.NextState != attempt.Submitted {
		t.Fatalf("revive(mined) = %+v, want ActionRevive", dec)
	}
	decPending := Reconcile(ReconcileInput{
		State:           attempt.Dropped,
		CurrentTxHash:   txHash,
		NonceAtApproval: 10,
		Profile:         sepolia,
		Obs:             &Observation{Status: Pending, TxHash: txHash, Nonce: 10},
	})
	if decPending.Action != ActionNoop {
		t.Fatalf("revive(pending) = %+v, want ActionNoop", decPending)
	}
	latest11 := uint64(11)
	decGiveUp := Reconcile(ReconcileInput{
		State:             attempt.Dropped,
		CurrentTxHash:     txHash,
		NonceAtApproval:   10,
		LatestSenderNonce: &latest11,
		ObsErr:            ErrNotFound,
	})
	if decGiveUp.Action != ActionGiveUp {
		t.Fatalf("dropped give up = %+v, want ActionGiveUp", decGiveUp)
	}

	// 3. Reorg vs lagging RPC + finality non-regression!
	decLag := Reconcile(ReconcileInput{
		State:         attempt.Confirmed,
		CurrentTxHash: txHash,
		ReorgLagging:  true,
	})
	if decLag.Action != ActionNoop || decLag.NextState != attempt.Confirmed {
		t.Fatalf("lagging RPC = %+v", decLag)
	}
	decReorg := Reconcile(ReconcileInput{
		State:         attempt.Confirmed,
		CurrentTxHash: txHash,
		IncludedBlock: 50,
		ReorgMoved:    true,
	})
	if decReorg.Action != ActionReorg || decReorg.NextState != attempt.Submitted || !decReorg.ClearInclusion || !decReorg.RemoveLedger {
		t.Fatalf("reorg = %+v", decReorg)
	}
	// Confirmed does not regress to Included when head lags behind ConfirmDepth!
	decNoRegress := Reconcile(ReconcileInput{
		State:           attempt.Confirmed,
		CurrentTxHash:   txHash,
		NonceAtApproval: 10,
		Profile:         sepolia,
		Obs:             &Observation{Status: Succeeded, TxHash: txHash, Nonce: 10, BlockNumber: 50, LatestBlock: 50, FinalizedBlock: 0},
	})
	if decNoRegress.NextState != attempt.Confirmed {
		t.Fatalf("lagging head regressed Confirmed to %s", decNoRegress.NextState)
	}

	// 4. Overdue unseen tx drops; already-seen tx NEVER drops by time (asks for replacement check).
	decDrop := Reconcile(ReconcileInput{
		State:         attempt.Submitted,
		CurrentTxHash: txHash,
		StartedAt:     now.Add(-31 * time.Minute),
		Now:           now,
		ObsErr:        ErrNotFound,
	})
	if decDrop.Action != ActionDrop || decDrop.NextState != attempt.Dropped {
		t.Fatalf("overdue unseen = %+v, want ActionDrop", decDrop)
	}
	obsNonce10 := uint64(10)
	decRepl := Reconcile(ReconcileInput{
		State:             attempt.Submitted,
		CurrentTxHash:     txHash,
		ObservedNonce:     &obsNonce10,
		LatestSenderNonce: &latest11,
		StartedAt:         now.Add(-2 * time.Hour),
		Now:               now,
		ObsErr:            ErrNotFound,
	})
	if decRepl.Action != ActionNeedReplacementCheck {
		t.Fatalf("seen tx overdue = %+v, want ActionNeedReplacementCheck", decRepl)
	}
}

func TestFindRecoverByNonceAndCheckReplacement(t *testing.T) {
	k := makeKey(t, "observe-recovery-key")
	from := core.Address(crypto.PubkeyToAddress(k.PublicKey))
	to := common.HexToAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	fromCommon := common.Address(from)

	pay := chain.Payload{
		ChainID: core.Anvil,
		From:    from,
		To:      core.Address(to),
		Value:   core.UnitsFromUint64(500),
	}
	expected := track.Expected{Payload: pay}

	txOrig := makeSignedTx(t, k, core.Anvil, 5, to, 500, nil, 21000, 10_000_000_000, 1_000_000_000)
	txSpeedUp := makeSignedTx(t, k, core.Anvil, 5, to, 500, nil, 21000, 25_000_000_000, 3_000_000_000)
	txCancel := makeSignedTx(t, k, core.Anvil, 5, fromCommon, 0, nil, 21000, 30_000_000_000, 4_000_000_000)
	txSecondSign := makeSignedTx(t, k, core.Anvil, 6, to, 500, nil, 21000, 10_000_000_000, 1_000_000_000)

	// Helper stub RPC serving specified mined txs by block height.
	makeChain := func(latest uint64, latestNonce uint64, prunedBelow uint64, byBlock map[uint64]*types.Transaction, nonceByBlock func(uint64) uint64) (readCaller *Observer, reads *uint64) {
		var count uint64
		obs, _ := New(fnCaller(func(_ context.Context, method string, args ...any) (json.RawMessage, error) {
			switch method {
			case "eth_getBlockByNumber":
				if args[0] == "latest" {
					_, hdr := makeHeader(t, latest, "latest")
					return hdr, nil
				}
				count++
				n, _ := hexutil.DecodeUint64(args[0].(string))
				var txs []json.RawMessage
				if tx, ok := byBlock[n]; ok && tx != nil {
					raw, _ := tx.MarshalJSON()
					txs = append(txs, raw)
				}
				out, _ := json.Marshal(map[string]any{"transactions": txs})
				return out, nil
			case "eth_getTransactionCount":
				tag := args[1].(string)
				if tag == "latest" {
					return json.RawMessage(`"` + hexutil.EncodeUint64(latestNonce) + `"`), nil
				}
				b, _ := hexutil.DecodeUint64(tag)
				if prunedBelow > 0 && b < prunedBelow {
					return nil, errors.New("missing trie node")
				}
				return json.RawMessage(`"` + hexutil.EncodeUint64(nonceByBlock(b)) + `"`), nil
			}
			return nil, errors.New("unexpected " + method)
		}))
		return obs, &count
	}

	// 1. Find via binary search + pruned fallback + 64-block cap.
	obsBin, readsBin := makeChain(64, 6, 0, map[uint64]*types.Transaction{40: txOrig}, func(b uint64) uint64 {
		if b >= 40 {
			return 6
		}
		return 5
	})
	hash, replacement, blk, err := obsBin.Find(context.Background(), expected, 5, 10)
	if err != nil || hash != [32]byte(txOrig.Hash()) || replacement != nil || blk != 40 || *readsBin != 1 {
		t.Fatalf("Find(binary): hash=%x replacement=%v blk=%d err=%v reads=%d", hash, replacement, blk, err, *readsBin)
	}

	obsPrunedCap, readsCap := makeChain(200, 6, 190, map[uint64]*types.Transaction{150: txOrig}, func(uint64) uint64 { return 5 })
	_, _, _, err = obsPrunedCap.Find(context.Background(), expected, 5, 10)
	if !errors.Is(err, track.ErrScanLimitExceeded) || *readsCap != track.MaxScanBlocks {
		t.Fatalf("Find(64-cap): err=%v reads=%d, want ErrScanLimitExceeded and %d reads", err, *readsCap, track.MaxScanBlocks)
	}

	// 2. CheckReplacement: wallet speed-up (follow) at same nonce rebinds to new hash with FeeEdited=true!
	n5 := uint64(5)
	obsFollow, _ := makeChain(50, 6, 0, map[uint64]*types.Transaction{35: txSpeedUp}, func(b uint64) uint64 {
		if b >= 35 {
			return 6
		}
		return 5
	})
	repDec, err := obsFollow.CheckReplacement(context.Background(), ReplacementRequest{
		Expected:        expected,
		CurrentTxHash:   [32]byte(txOrig.Hash()),
		NonceAtApproval: 5,
		ObservedNonce:   &n5,
		StartBlock:      10,
	})
	if err != nil || repDec.Action != ReplacementFollow || repDec.NextState != attempt.Submitted ||
		repDec.NewTxHash != [32]byte(txSpeedUp.Hash()) || !repDec.FeeEdited ||
		repDec.FeeCap != core.UnitsFromUint64(25_000_000_000) {
		t.Fatalf("CheckReplacement(speed-up follow) = %+v, %v", repDec, err)
	}

	// 3. CheckReplacement: same-nonce 0-value self-transfer cancel -> Replaced!
	obsCancel, _ := makeChain(50, 6, 0, map[uint64]*types.Transaction{35: txCancel}, func(b uint64) uint64 {
		if b >= 35 {
			return 6
		}
		return 5
	})
	if hash, replacement, _, err := obsCancel.Find(context.Background(), expected, 5, 10); err != nil ||
		hash != [32]byte(txCancel.Hash()) || replacement == nil || replacement.Hash() != txCancel.Hash() {
		t.Fatalf("Find(cancel) = %x, %v, %v", hash, replacement, err)
	}
	repCancel, err := obsCancel.CheckReplacement(context.Background(), ReplacementRequest{
		Expected:        expected,
		CurrentTxHash:   [32]byte(txOrig.Hash()),
		NonceAtApproval: 5,
		ObservedNonce:   &n5,
		StartBlock:      10,
	})
	if err != nil || repCancel.Action != ReplacementReplaced || repCancel.NextState != attempt.Replaced ||
		repCancel.NewTxHash != [32]byte(txCancel.Hash()) {
		t.Fatalf("CheckReplacement(cancel) = %+v, %v", repCancel, err)
	}

	// 4. CheckReplacement: unseen & overdue with no match -> Dropped!
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	obsDrop, _ := makeChain(50, 5, 0, nil, func(uint64) uint64 { return 5 })
	repDrop, err := obsDrop.CheckReplacement(context.Background(), ReplacementRequest{
		Expected:        expected,
		CurrentTxHash:   [32]byte(txOrig.Hash()),
		NonceAtApproval: 5,
		ObservedNonce:   nil,
		StartBlock:      10,
		StartedAt:       now.Add(-45 * time.Minute),
		Now:             now,
	})
	if err != nil || repDrop.Action != ReplacementDrop || repDrop.NextState != attempt.Dropped {
		t.Fatalf("CheckReplacement(drop) = %+v, %v", repDrop, err)
	}

	// 5. RecoverByNonce + Account: closed-tab batch binding AND second signing ErrUnapprovedTransaction!
	obsRec, _ := makeChain(60, 7, 0, map[uint64]*types.Transaction{
		30: txOrig,
		45: txSecondSign,
	}, func(b uint64) uint64 {
		switch {
		case b >= 45:
			return 7
		case b >= 30:
			return 6
		default:
			return 5
		}
	})
	// Closed tab batch: two open siblings in batch_1 both bind to txOrig!
	batchWatches := []Watch{
		{AttemptID: "att_b1", RecordID: "rec_1", BatchID: "batch_1", State: attempt.Dispatching, Expected: expected, NonceAtApproval: 5},
		{AttemptID: "att_b2", RecordID: "rec_2", BatchID: "batch_1", State: attempt.Dispatching, Expected: expected, NonceAtApproval: 5},
	}
	accBind := Account(txOrig, batchWatches, false)
	if accBind.Action != AccountBind || len(accBind.TargetAttemptIDs) != 2 {
		t.Fatalf("Account(closed-tab batch) = %+v, want 2 bound siblings", accBind)
	}

	// Bound watch already has txOrig at nonce 5; txSecondSign at nonce 6 triggers ErrUnapprovedTransaction!
	boundWatches := []Watch{
		{
			AttemptID:       "att_1",
			RecordID:        "rec_1",
			State:           attempt.Submitted,
			Expected:        expected,
			NonceAtApproval: 5,
			TxHash:          [32]byte(txOrig.Hash()),
			ObservedNonce:   &n5,
		},
	}
	recRes, err := obsRec.RecoverByNonce(context.Background(), from, 5, 10, boundWatches, func(h [32]byte) bool {
		return h == [32]byte(txOrig.Hash())
	})
	if err != nil || len(recRes.Decisions) != 2 {
		t.Fatalf("RecoverByNonce = %+v, %v", recRes, err)
	}
	if recRes.Decisions[0].Action != AccountAlreadyAccounted {
		t.Fatalf("nonce 5 decision = %+v, want AccountAlreadyAccounted", recRes.Decisions[0])
	}
	if recRes.Decisions[1].Action != AccountUnapproved || !errors.Is(recRes.Decisions[1].Err, ErrUnapprovedTransaction) {
		t.Fatalf("nonce 6 decision = %+v, want AccountUnapproved + ErrUnapprovedTransaction", recRes.Decisions[1])
	}
	if recRes.ScannedToNonce != 7 {
		t.Fatalf("ScannedToNonce = %d, want 7", recRes.ScannedToNonce)
	}

	// Unseen in-flight bound watch holds ScannedToNonce mark at AccountWait!
	unseenBound := []Watch{
		{
			AttemptID:       "att_unseen",
			RecordID:        "rec_u",
			State:           attempt.Submitted,
			Expected:        expected,
			NonceAtApproval: 5,
			TxHash:          [32]byte{0xee},
			ObservedNonce:   nil,
		},
	}
	waitRes, err := obsRec.RecoverByNonce(context.Background(), from, 5, 10, unseenBound, nil)
	if err != nil || waitRes.Decisions[0].Action != AccountWait || waitRes.ScannedToNonce != 5 {
		t.Fatalf("RecoverByNonce(wait) = %+v, %v, want AccountWait holding mark at 5", waitRes, err)
	}
}
