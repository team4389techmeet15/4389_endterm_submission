package track

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

var (
	addrTo    = common.HexToAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	addrOther = common.HexToAddress("0x14dC79964da2C08b23698B3D3cc7Ca32193d9955")
)

func testKey(t *testing.T, seed string) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.ToECDSA(crypto.Keccak256([]byte(seed)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func signTx(t *testing.T, k *ecdsa.PrivateKey, chainID uint64, data types.TxData) *types.Transaction {
	t.Helper()
	tx, err := types.SignNewTx(k, types.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), data)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func dynamicTx(chainID uint64, to *common.Address, value int64, data []byte, gas uint64, feeCap, tipCap int64) *types.DynamicFeeTx {
	return &types.DynamicFeeTx{
		ChainID:   new(big.Int).SetUint64(chainID),
		Nonce:     3,
		GasTipCap: big.NewInt(tipCap),
		GasFeeCap: big.NewInt(feeCap),
		Gas:       gas,
		To:        to,
		Value:     big.NewInt(value),
		Data:      data,
	}
}

func makeAuth(t *testing.T, signer *ecdsa.PrivateKey, chainID uint64, addr common.Address) types.SetCodeAuthorization {
	t.Helper()
	var a types.SetCodeAuthorization
	js := `{"chainId":"` + hexutil.EncodeUint64(chainID) + `","address":"` + addr.Hex() + `","nonce":"0x4","yParity":"0x0","r":"0x0","s":"0x0"}`
	if err := json.Unmarshal([]byte(js), &a); err != nil {
		t.Fatal(err)
	}
	signed, err := types.SignSetCode(signer, a)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func makeType4Tx(t *testing.T, signer *ecdsa.PrivateKey, chainID uint64, to common.Address, value int64, data []byte, auths ...types.SetCodeAuthorization) *types.Transaction {
	t.Helper()
	list := []byte("[]")
	if len(auths) > 0 {
		var err error
		list, err = json.Marshal(auths)
		if err != nil {
			t.Fatal(err)
		}
	}
	js := `{"type":"0x4","chainId":"` + hexutil.EncodeUint64(chainID) + `","nonce":"0x3","maxPriorityFeePerGas":"0x1","maxFeePerGas":"0xa","gas":"0x186a0",` +
		`"to":"` + to.Hex() + `","value":"` + hexutil.EncodeUint64(uint64(value)) + `","input":"` + hexutil.Encode(data) + `","accessList":[],"authorizationList":` + string(list) + `,` +
		`"v":"0x0","r":"0x0","s":"0x0","yParity":"0x0"}`
	var tx types.Transaction
	if err := tx.UnmarshalJSON([]byte(js)); err != nil {
		t.Fatal(err)
	}
	signed, err := types.SignTx(&tx, types.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), signer)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func makeType3BlobTx(t *testing.T, signer *ecdsa.PrivateKey, chainID uint64, to common.Address, value int64) *types.Transaction {
	t.Helper()
	blobHash := common.HexToHash("0x0100000000000000000000000000000000000000000000000000000000000001")
	js := `{"type":"0x3","chainId":"` + hexutil.EncodeUint64(chainID) + `","nonce":"0x3","maxPriorityFeePerGas":"0x1","maxFeePerGas":"0xa","gas":"0x5208",` +
		`"to":"` + to.Hex() + `","value":"` + hexutil.EncodeUint64(uint64(value)) + `","input":"0x","accessList":[],"maxFeePerBlobGas":"0x1","blobVersionedHashes":["` + blobHash.Hex() + `"],` +
		`"v":"0x0","r":"0x0","s":"0x0","yParity":"0x0"}`
	var tx types.Transaction
	if err := tx.UnmarshalJSON([]byte(js)); err != nil {
		t.Fatal(err)
	}
	signed, err := types.SignTx(&tx, types.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), signer)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestVerifySinglePaymentAndFeeEdits(t *testing.T) {
	k := testKey(t, "track-verify-key-1")
	k2 := testKey(t, "track-verify-key-2")
	from := core.Address(crypto.PubkeyToAddress(k.PublicKey))
	want := Expected{
		Payload: chain.Payload{
			ChainID: core.Anvil,
			From:    from,
			To:      core.Address(addrTo),
			Value:   core.UnitsFromUint64(1000),
		},
	}

	// Valid type-2 transaction (including elevated user-edited gas fees) passes!
	good := signTx(t, k, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrTo, 1000, nil, 55000, 9999999999, 500000000))
	sender, diffs, err := Verify(good, good.Hash(), want)
	if err != nil || sender != from || len(diffs) != 0 {
		t.Fatalf("valid tx rejected: sender=%s diffs=%v err=%v", sender, diffs, err)
	}

	// Hash mismatch -> ErrInconsistent.
	if _, _, err := Verify(good, common.Hash{0x99}, want); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("hash mismatch err = %v, want ErrInconsistent", err)
	}
	if _, _, err := Verify(nil, good.Hash(), want); !errors.Is(err, ErrInconsistent) {
		t.Fatalf("nil tx err = %v, want ErrInconsistent", err)
	}

	// Wrong fields / signer / blob / unexpected type-4 -> ErrPostSignMismatch.
	delegator := common.Address(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
	badCases := map[string]*types.Transaction{
		"wrong_signer":      signTx(t, k2, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrTo, 1000, nil, 21000, 10, 1)),
		"wrong_recipient":   signTx(t, k, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrOther, 1000, nil, 21000, 10, 1)),
		"contract_creation": signTx(t, k, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), nil, 1000, nil, 21000, 10, 1)),
		"wrong_value":       signTx(t, k, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrTo, 1001, nil, 21000, 10, 1)),
		"wrong_data":        signTx(t, k, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrTo, 1000, []byte{0x01}, 21000, 10, 1)),
		"wrong_chain":       signTx(t, k, uint64(core.Sepolia), dynamicTx(uint64(core.Sepolia), &addrTo, 1000, nil, 21000, 10, 1)),
		"type3_blob":        makeType3BlobTx(t, k, uint64(core.Anvil), addrTo, 1000),
		"type4_single_pay":  makeType4Tx(t, k, uint64(core.Anvil), addrTo, 1000, nil, makeAuth(t, k, uint64(core.Anvil), delegator)),
	}
	for name, tx := range badCases {
		_, diffs, err := Verify(tx, tx.Hash(), want)
		if !errors.Is(err, ErrPostSignMismatch) || len(diffs) == 0 {
			t.Errorf("%s: diffs=%v err=%v, want ErrPostSignMismatch", name, diffs, err)
		}
	}
}

func TestVerifyType4BatchAuthorizations(t *testing.T) {
	k := testKey(t, "track-batch-key-1")
	k2 := testKey(t, "track-batch-key-2")
	fromCommon := crypto.PubkeyToAddress(k.PublicKey)
	from := core.Address(fromCommon)
	delegator := common.Address(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
	batchData := []byte{0xe9, 0xae, 0x5c, 0x53, 0x01, 0x02}

	wantBatch := Expected{
		Payload: chain.Payload{
			ChainID: core.Sepolia,
			From:    from,
			To:      from,
			Value:   core.ZeroUnits(),
			Data:    batchData,
		},
		AllowType4Batch: true,
	}

	// Valid batch cases: type-2 (already delegated), type-4 with exact chain, type-4 with chain 0.
	validTxs := map[string]*types.Transaction{
		"type2_already_delegated": signTx(t, k, uint64(core.Sepolia), dynamicTx(uint64(core.Sepolia), &fromCommon, 0, batchData, 100000, 20, 2)),
		"type4_exact_chain":       makeType4Tx(t, k, uint64(core.Sepolia), fromCommon, 0, batchData, makeAuth(t, k, uint64(core.Sepolia), delegator)),
		"type4_chain_zero":        makeType4Tx(t, k, uint64(core.Sepolia), fromCommon, 0, batchData, makeAuth(t, k, 0, delegator)),
	}
	for name, tx := range validTxs {
		sender, diffs, err := Verify(tx, tx.Hash(), wantBatch)
		if err != nil || sender != from || len(diffs) != 0 {
			t.Errorf("%s: sender=%s diffs=%v err=%v, want clean pass", name, sender, diffs, err)
		}
	}

	// Invalid type-4 authorization cases must all return ErrPostSignMismatch.
	invalidTxs := map[string]*types.Transaction{
		"foreign_delegator": makeType4Tx(t, k, uint64(core.Sepolia), fromCommon, 0, batchData, makeAuth(t, k, uint64(core.Sepolia), addrOther)),
		"wrong_auth_chain":  makeType4Tx(t, k, uint64(core.Sepolia), fromCommon, 0, batchData, makeAuth(t, k, uint64(core.Anvil), delegator)),
		"wrong_auth_signer": makeType4Tx(t, k, uint64(core.Sepolia), fromCommon, 0, batchData, makeAuth(t, k2, uint64(core.Sepolia), delegator)),
		"mixed_good_bad": makeType4Tx(t, k, uint64(core.Sepolia), fromCommon, 0, batchData,
			makeAuth(t, k, uint64(core.Sepolia), delegator),
			makeAuth(t, k, uint64(core.Sepolia), addrOther),
		),
		"empty_auth_list": makeType4Tx(t, k, uint64(core.Sepolia), fromCommon, 0, batchData),
	}
	for name, tx := range invalidTxs {
		_, diffs, err := Verify(tx, tx.Hash(), wantBatch)
		if !errors.Is(err, ErrPostSignMismatch) || len(diffs) == 0 {
			t.Errorf("%s: diffs=%v err=%v, want ErrPostSignMismatch", name, diffs, err)
		}
	}

	// Even a valid batch type-4 must fail when AllowType4Batch is false!
	noType4 := wantBatch
	noType4.AllowType4Batch = false
	if _, _, err := Verify(validTxs["type4_exact_chain"], validTxs["type4_exact_chain"].Hash(), noType4); !errors.Is(err, ErrPostSignMismatch) {
		t.Fatalf("type-4 accepted with AllowType4Batch=false: %v", err)
	}
}

func TestSettleAndPreserveHigherState(t *testing.T) {
	devnet := ProfileForChain(core.Anvil)
	sepolia := ProfileForChain(core.Sepolia)
	if sepolia.ConfirmDepth != DefaultConfirmDepth || DefaultConfirmDepth != 2 {
		t.Fatalf("Sepolia ConfirmDepth = %d, want 2", sepolia.ConfirmDepth)
	}

	cases := []struct {
		p                         Profile
		included, head, finalized uint64
		want                      Finality
	}{
		{devnet, 10, 10, 0, Final},
		{devnet, 10, 9, 0, Final},
		{sepolia, 10, 9, 0, Included},
		{sepolia, 10, 10, 0, Included},
		{sepolia, 10, 11, 0, Included},
		{sepolia, 10, 11, 10, Included}, // depth check precedes finalized
		{sepolia, 10, 12, 0, Confirmed},
		{sepolia, 10, 12, 9, Confirmed},
		{sepolia, 10, 12, 10, Final},
		{sepolia, 10, 80, 11, Final},
	}
	for _, tc := range cases {
		if got := Settle(tc.p, tc.included, tc.head, tc.finalized); got != tc.want {
			t.Errorf("Settle(%d, inc=%d, head=%d, fin=%d) = %s, want %s", tc.p.ChainID, tc.included, tc.head, tc.finalized, got, tc.want)
		}
	}

	// PreserveHigherState prevents lagging RPC regression.
	if got := PreserveHigherState(Final, Included); got != Final {
		t.Fatalf("Final regressed to %s", got)
	}
	if got := PreserveHigherState(Final, Confirmed); got != Final {
		t.Fatalf("Final regressed to %s", got)
	}
	if got := PreserveHigherState(Confirmed, Included); got != Confirmed {
		t.Fatalf("Confirmed regressed to %s", got)
	}
	if got := PreserveHigherState(Included, Confirmed); got != Confirmed {
		t.Fatalf("Included failed to advance to Confirmed: %s", got)
	}
	if got := PreserveHigherState(Confirmed, Final); got != Final {
		t.Fatalf("Confirmed failed to advance to Final: %s", got)
	}
}

func makeVerifiedHeaderJSON(t *testing.T, num uint64, extra []byte) (common.Hash, json.RawMessage) {
	t.Helper()
	h := &types.Header{
		Number:     new(big.Int).SetUint64(num),
		Difficulty: big.NewInt(0),
		Extra:      extra,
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

type stubCaller func(ctx context.Context, method string, args ...any) (json.RawMessage, error)

func (f stubCaller) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	return f(ctx, method, args...)
}

func TestCheckReorgAndVerifyBlockCanonical(t *testing.T) {
	hashA, headerA := makeVerifiedHeaderJSON(t, 42, []byte("canon-a"))
	hashB, headerB := makeVerifiedHeaderJSON(t, 42, []byte("reorg-b"))

	// 1. Receipt matches recorded block -> no RPC call needed, not moved, not lagging.
	moved, lagging, err := CheckReorg(context.Background(), stubCaller(func(context.Context, string, ...any) (json.RawMessage, error) {
		t.Fatal("unexpected RPC call when receipt matches recorded block")
		return nil, nil
	}), 42, hashA, &hashA)
	if err != nil || moved || lagging {
		t.Fatalf("same block: moved=%v lagging=%v err=%v", moved, lagging, err)
	}

	// 2. Receipt missing, but canonical header at height 42 still hashes to hashA -> lagging RPC!
	moved, lagging, err = CheckReorg(context.Background(), stubCaller(func(_ context.Context, method string, args ...any) (json.RawMessage, error) {
		if method == "eth_getBlockByNumber" && args[0] == "0x2a" {
			return headerA, nil
		}
		return nil, errors.New("unexpected call")
	}), 42, hashA, nil)
	if err != nil || moved || !lagging {
		t.Fatalf("lagging RPC: moved=%v lagging=%v err=%v, want lagging=true", moved, lagging, err)
	}

	// 3. Canonical header at height 42 now hashes to hashB != hashA -> verified reorg!
	reorgCaller := stubCaller(func(_ context.Context, method string, args ...any) (json.RawMessage, error) {
		if method == "eth_getBlockByNumber" && args[0] == "0x2a" {
			return headerB, nil
		}
		return nil, errors.New("unexpected call")
	})
	moved, lagging, err = CheckReorg(context.Background(), reorgCaller, 42, hashA, &hashB)
	if err != nil || !moved || lagging {
		t.Fatalf("verified reorg: moved=%v lagging=%v err=%v, want moved=true", moved, lagging, err)
	}
	if err := VerifyBlockCanonical(context.Background(), reorgCaller, 42, hashA); !errors.Is(err, ErrReorg) {
		t.Fatalf("VerifyBlockCanonical(reorg) = %v, want ErrReorg", err)
	}

	// 4. Block disappeared (null) -> verified reorg!
	nullCaller := stubCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		return json.RawMessage("null"), nil
	})
	moved, lagging, err = CheckReorg(context.Background(), nullCaller, 42, hashA, nil)
	if err != nil || !moved || lagging {
		t.Fatalf("vanished block: moved=%v lagging=%v err=%v, want moved=true", moved, lagging, err)
	}
	if err := VerifyBlockCanonical(context.Background(), nullCaller, 42, hashA); !errors.Is(err, ErrReorg) {
		t.Fatalf("VerifyBlockCanonical(null) = %v, want ErrReorg", err)
	}

	// 5. Forged header (reported hash doesn't match local Header.Hash()) -> read.ErrHeaderHash!
	var forged map[string]any
	_ = json.Unmarshal(headerA, &forged)
	forged["hash"] = hashB.Hex()
	forgedRaw, _ := json.Marshal(forged)
	forgedCaller := stubCaller(func(context.Context, string, ...any) (json.RawMessage, error) {
		return forgedRaw, nil
	})
	if err := VerifyBlockCanonical(context.Background(), forgedCaller, 42, hashB); !errors.Is(err, read.ErrHeaderHash) {
		t.Fatalf("VerifyBlockCanonical(forged) = %v, want read.ErrHeaderHash", err)
	}
}

func TestFetchInconsistencyChecks(t *testing.T) {
	k := testKey(t, "track-fetch-key")
	tx := signTx(t, k, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrTo, 1000, nil, 21000, 10, 1))
	otherTx := signTx(t, k, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrOther, 1000, nil, 21000, 10, 1))
	baseReceipt := &types.Receipt{
		Type:              tx.Type(),
		Status:            types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 21000,
		GasUsed:           21000,
		TxHash:            tx.Hash(),
		BlockNumber:       big.NewInt(7),
		TransactionIndex:  0,
		EffectiveGasPrice: big.NewInt(5),
		Logs:              []*types.Log{},
	}
	h := &types.Header{
		Number:      big.NewInt(7),
		Difficulty:  big.NewInt(0),
		Extra:       []byte("blk7"),
		GasUsed:     baseReceipt.CumulativeGasUsed,
		TxHash:      read.TransactionsRoot(types.Transactions{tx}),
		ReceiptHash: read.ReceiptsRoot(types.Receipts{baseReceipt}),
	}
	blockHash := h.Hash()
	rawHdr, _ := json.Marshal(h)
	var hdrObj map[string]any
	_ = json.Unmarshal(rawHdr, &hdrObj)
	hdrObj["hash"] = blockHash.Hex()

	minedTxJSON := func(t *testing.T, x *types.Transaction, bh common.Hash) json.RawMessage {
		raw, _ := x.MarshalJSON()
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["blockHash"] = bh.Hex()
		m["blockNumber"] = "0x7"
		m["transactionIndex"] = "0x0"
		out, _ := json.Marshal(m)
		return out
	}
	hdrObj["transactions"] = []json.RawMessage{minedTxJSON(t, tx, blockHash)}
	headerJSON, _ := json.Marshal(hdrObj)
	bloom, _ := json.Marshal(types.Bloom{})
	receiptJSON := func(txHash, bh common.Hash, gasPrice string) json.RawMessage {
		return json.RawMessage(`{"type":"0x2","status":"0x1","cumulativeGasUsed":"0x5208","logsBloom":` + string(bloom) +
			`,"blockNumber":"0x7","blockHash":"` + bh.Hex() + `","transactionHash":"` + txHash.Hex() +
			`","transactionIndex":"0x0","gasUsed":"0x5208"` + gasPrice + `,"logs":[]}`)
	}
	const price = `,"effectiveGasPrice":"0x5"`

	makeCaller := func(txR, recR, blkR json.RawMessage) read.Caller {
		return stubCaller(func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
			switch method {
			case "eth_getTransactionByHash":
				return txR, nil
			case "eth_getTransactionReceipt":
				return recR, nil
			case "eth_getBlockByNumber":
				return blkR, nil
			case "eth_getBlockReceipts":
				return json.Marshal([]json.RawMessage{recR})
			}
			return nil, errors.New("unexpected " + method)
		})
	}

	// Good mined transaction.
	m, err := Fetch(context.Background(), makeCaller(minedTxJSON(t, tx, blockHash), receiptJSON(tx.Hash(), blockHash, price), headerJSON), tx.Hash())
	if err != nil || m.Tx == nil || m.Receipt == nil || m.Header == nil || m.Header.Hash() != blockHash {
		t.Fatalf("Fetch good failed: %+v, %v", m, err)
	}

	// Bad/inconsistent RPC responses must return ErrInconsistent.
	badCases := map[string]read.Caller{
		"receipt_wrong_txhash":  makeCaller(minedTxJSON(t, tx, blockHash), receiptJSON(common.Hash{1}, blockHash, price), headerJSON),
		"receipt_wrong_block":   makeCaller(minedTxJSON(t, tx, blockHash), receiptJSON(tx.Hash(), common.Hash{2}, price), headerJSON),
		"both_wrong_block":      makeCaller(minedTxJSON(t, tx, common.Hash{2}), receiptJSON(tx.Hash(), common.Hash{2}, price), headerJSON),
		"missing_eff_gas_price": makeCaller(minedTxJSON(t, tx, blockHash), receiptJSON(tx.Hash(), blockHash, ""), headerJSON),
		"mined_without_receipt": makeCaller(minedTxJSON(t, tx, blockHash), json.RawMessage("null"), headerJSON),
		"swapped_tx_for_hash":   makeCaller(minedTxJSON(t, otherTx, blockHash), receiptJSON(tx.Hash(), blockHash, price), headerJSON),
	}
	for name, c := range badCases {
		if _, err := Fetch(context.Background(), c, tx.Hash()); !errors.Is(err, ErrInconsistent) {
			t.Errorf("%s: err=%v, want ErrInconsistent", name, err)
		}
	}
}

type mockNonceChain struct {
	t           *testing.T
	latest      uint64
	txBlock     uint64
	tx          *types.Transaction
	spoofTx     *types.Transaction // signed by another key at same nonce, spoofed "from" in JSON
	sender      core.Address
	prunedBelow uint64
	blockReads  uint64
}

func (m *mockNonceChain) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	decodeNum := func(v any) uint64 {
		n, _ := hexutil.DecodeUint64(v.(string))
		return n
	}
	switch method {
	case "eth_getBlockByNumber":
		if args[0] == "latest" {
			_, raw := makeVerifiedHeaderJSON(m.t, m.latest, []byte("latest"))
			return raw, nil
		}
		m.blockReads++
		blkNum := decodeNum(args[0])
		var txs []json.RawMessage
		if m.spoofTx != nil && blkNum == m.txBlock-1 {
			raw, _ := m.spoofTx.MarshalJSON()
			var obj map[string]any
			_ = json.Unmarshal(raw, &obj)
			obj["from"] = m.sender.Checksum() // spoof RPC "from" field!
			raw, _ = json.Marshal(obj)
			txs = append(txs, raw)
		}
		if m.tx != nil && blkNum == m.txBlock {
			raw, _ := m.tx.MarshalJSON()
			txs = append(txs, raw)
		}
		out, _ := json.Marshal(map[string]any{"transactions": txs})
		return out, nil
	case "eth_getTransactionCount":
		tag := args[1].(string)
		if m.prunedBelow > 0 && tag != "latest" && decodeNum(tag) < m.prunedBelow {
			return nil, errors.New("missing trie node")
		}
		n := uint64(3)
		if m.tx != nil && (tag == "latest" || decodeNum(tag) >= m.txBlock) {
			n = 4
		}
		return json.RawMessage(`"` + hexutil.EncodeUint64(n) + `"`), nil
	}
	return nil, errors.New("unexpected " + method)
}

func TestAtNonceBinaryPrunedLinearAndCap64(t *testing.T) {
	k := testKey(t, "track-nonce-key-1")
	kOther := testKey(t, "track-nonce-key-other")
	sender := core.Address(crypto.PubkeyToAddress(k.PublicKey))
	tx := signTx(t, k, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrTo, 1000, nil, 21000, 10, 1))
	spoofTx := signTx(t, kOther, uint64(core.Anvil), dynamicTx(uint64(core.Anvil), &addrTo, 1000, nil, 21000, 10, 1))

	// 1. Archive node binary search finds tx at block 40 in exactly 1 block read.
	c := &mockNonceChain{t: t, latest: 64, txBlock: 40, tx: tx, sender: sender}
	res, err := AtNonce(context.Background(), c, sender, 3, 10)
	if err != nil || res.Tx == nil || res.Tx.Hash() != tx.Hash() || res.Block != 40 || c.blockReads != 1 {
		t.Fatalf("binary search: res=%+v err=%v reads=%d", res, err, c.blockReads)
	}

	// 2. Pruned node falls back to linear scan, ignores spoofed RPC "from" at block 39, finds genuine tx at block 40!
	c = &mockNonceChain{t: t, latest: 64, txBlock: 40, tx: tx, spoofTx: spoofTx, sender: sender, prunedBelow: 54}
	res, err = AtNonce(context.Background(), c, sender, 3, 10)
	if err != nil || res.Tx == nil || res.Tx.Hash() != tx.Hash() || res.Block != 40 || c.blockReads < 2 {
		t.Fatalf("pruned linear fallback: res=%+v err=%v reads=%d", res, err, c.blockReads)
	}

	// 3. Unused nonce returns nil tx with 0 block reads.
	c = &mockNonceChain{t: t, latest: 64, txBlock: 40, tx: tx, sender: sender}
	res, err = AtNonce(context.Background(), c, sender, 4, 10)
	if err != nil || res.Tx != nil || c.blockReads != 0 {
		t.Fatalf("unused nonce: res=%+v err=%v reads=%d", res, err, c.blockReads)
	}

	// 4. Hard MaxScanBlocks = 64 cap on pruned 200-block window when tx lies beyond 64 blocks!
	c = &mockNonceChain{t: t, latest: 200, txBlock: 150, tx: tx, sender: sender, prunedBelow: 190}
	res, err = AtNonce(context.Background(), c, sender, 3, 10)
	if !errors.Is(err, ErrScanLimitExceeded) || !res.Truncated || res.Tx != nil {
		t.Fatalf("64-block cap: res=%+v err=%v, want ErrScanLimitExceeded + Truncated", res, err)
	}
	if c.blockReads != MaxScanBlocks {
		t.Fatalf("64-block cap performed %d block reads, want exactly %d", c.blockReads, MaxScanBlocks)
	}
	if res.ScannedTo != 10+MaxScanBlocks {
		t.Fatalf("ScannedTo = %d, want %d", res.ScannedTo, 10+MaxScanBlocks)
	}
}
