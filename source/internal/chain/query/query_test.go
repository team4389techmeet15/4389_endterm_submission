package query

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// mockRPC is safe for concurrent calls, as Activity fetches blocks in parallel.
type mockRPC struct {
	fn    func(method string, args ...any) (json.RawMessage, error)
	mu    sync.Mutex
	calls []string
}

func (m *mockRPC) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	m.mu.Lock()
	m.calls = append(m.calls, method)
	m.mu.Unlock()
	return m.fn(method, args...)
}

func makeBlockJSON(t *testing.T, num uint64, txs []*types.Transaction, parent ...common.Hash) (json.RawMessage, common.Hash) {
	t.Helper()
	return makeBlockAtTimeJSON(t, num, 1_700_000_000+num*12, txs, parent...)
}

func makeBlockAtTimeJSON(t *testing.T, num, timestamp uint64, txs []*types.Transaction, parent ...common.Hash) (json.RawMessage, common.Hash) {
	t.Helper()
	raw, hash, _ := makeBlockWithReceiptsAtTimeJSON(t, num, timestamp, txs, nil, parent...)
	return raw, hash
}

func makeBlockWithReceiptsJSON(t *testing.T, num uint64, txs []*types.Transaction, receipts []*types.Receipt, parent ...common.Hash) (json.RawMessage, common.Hash, json.RawMessage) {
	t.Helper()
	return makeBlockWithReceiptsAtTimeJSON(t, num, 1_700_000_000+num*12, txs, receipts, parent...)
}

func makeBlockWithReceiptsAtTimeJSON(t *testing.T, num, timestamp uint64, txs []*types.Transaction, receipts []*types.Receipt, parent ...common.Hash) (json.RawMessage, common.Hash, json.RawMessage) {
	t.Helper()
	receiptRoot := types.EmptyReceiptsHash
	if len(receipts) > 0 {
		receiptRoot = read.ReceiptsRoot(receipts)
	}
	h := &types.Header{
		Number:      new(big.Int).SetUint64(num),
		Difficulty:  big.NewInt(0),
		Time:        timestamp,
		TxHash:      transactionRoot(txs),
		ReceiptHash: receiptRoot,
		BaseFee:     big.NewInt(0),
	}
	if len(receipts) > 0 {
		h.GasUsed = receipts[len(receipts)-1].CumulativeGasUsed
	} else if len(txs) != 0 {
		h.GasUsed = uint64(len(txs)) * 50_000
	}
	if len(parent) != 0 {
		h.ParentHash = parent[0]
	}
	rawHeader, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(rawHeader, &obj); err != nil {
		t.Fatal(err)
	}
	hash := h.Hash()
	obj["hash"] = hash.Hex()

	rawTxs := make([]json.RawMessage, len(txs))
	for i, tx := range txs {
		b, err := tx.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		var txObj map[string]any
		if err := json.Unmarshal(b, &txObj); err != nil {
			t.Fatal(err)
		}
		txObj["blockHash"] = hash.Hex()
		txObj["blockNumber"] = hexutil.EncodeUint64(num)
		txObj["transactionIndex"] = hexutil.EncodeUint64(uint64(i))
		rawTxs[i], _ = json.Marshal(txObj)
	}
	obj["transactions"] = rawTxs
	out, _ := json.Marshal(obj)

	var recsOut json.RawMessage
	if receipts != nil {
		rawRecs := make([]json.RawMessage, len(receipts))
		for i, r := range receipts {
			cp := *r
			cp.BlockHash = hash
			cp.BlockNumber = new(big.Int).SetUint64(num)
			cp.TransactionIndex = uint(i)
			if i < len(txs) && cp.TxHash == (common.Hash{}) {
				cp.TxHash = txs[i].Hash()
			}
			b, err := cp.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			rawRecs[i] = b
		}
		recsOut, _ = json.Marshal(rawRecs)
	}
	return out, hash, recsOut
}

func signTx(t *testing.T, key *ecdsa.PrivateKey, chainID uint64, nonce uint64, to common.Address, value *big.Int, data []byte) *types.Transaction {
	t.Helper()
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   new(big.Int).SetUint64(chainID),
		Nonce:     nonce,
		GasTipCap: big.NewInt(1_000_000_000),
		GasFeeCap: big.NewInt(2_000_000_000),
		Gas:       100_000,
		To:        &to,
		Value:     value,
		Data:      data,
	})
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestBalanceQueryAllAndSingleAsset(t *testing.T) {
	reg, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	dai, _ := reg.BySymbol("DAI")
	blockJSON, headHash := makeBlockJSON(t, 10, nil)
	acct, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")

	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_getBalance", "eth_getCode", "eth_call":
			want := read.BlockHashParam{BlockHash: headHash.Hex(), RequireCanonical: true}
			if got := args[1]; got != want {
				t.Fatalf("%s pin = %#v, want %#v", method, got, want)
			}
		}
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getBlockByNumber":
			return blockJSON, nil
		case "eth_getBalance":
			return json.RawMessage(`"0x1bc16d674ec80000"`), nil // 2 ETH
		case "eth_getCode":
			return json.RawMessage(`"0x6000"`), nil
		case "eth_call":
			callObj := args[0].(map[string]any)
			data := callObj["data"].(string)
			to := callObj["to"].(string)
			addr, err := core.ParseAddress(to)
			tok, ok := reg.ByAddress(addr)
			if err != nil || !ok {
				return nil, rpc.ErrMethod
			}
			if strings.HasPrefix(data, "0x313ce567") {
				return json.RawMessage(fmt.Sprintf(`"0x%064x"`, tok.Decimals)), nil
			}
			// balanceOf -> 5_000_000 (5 USDC), 1e18 (1 DAI), or zero
			switch tok {
			case usdc:
				return json.RawMessage(`"0x` + strings.Repeat("0", 58) + `4c4b40"`), nil
			case dai:
				return json.RawMessage(`"0x` + strings.Repeat("0", 49) + `de0b6b3a7640000"`), nil
			}
			return json.RawMessage(fmt.Sprintf(`"0x%064x"`, 0)), nil
		}
		return nil, rpc.ErrMethod
	}}

	reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
	svc := &Service{Reader: reader, RPC: m, Registry: reg}

	all, err := svc.Balance(context.Background(), acct, "")
	if err != nil {
		t.Fatalf("Balance(all): %v", err)
	}
	if len(all.Balances) != len(reg.Tokens()) {
		t.Fatalf("len(Balances) = %d, want %d", len(all.Balances), len(reg.Tokens()))
	}
	if disp := all.Display(); !strings.Contains(disp, "2 ETH") || !strings.Contains(disp, "5 USDC") || !strings.Contains(disp, "1 DAI") {
		t.Fatalf("unexpected Display:\n%s", disp)
	}

	onlyUSDC, err := svc.Balance(context.Background(), acct, "usdc")
	if err != nil || len(onlyUSDC.Balances) != 1 || onlyUSDC.Balances[0].Asset != "USDC" {
		t.Fatalf("Balance(usdc): %+v err=%v", onlyUSDC, err)
	}

	for _, tc := range []struct {
		assets []string
		want   []string
	}{
		{[]string{"usdc", "eth", "USDC"}, []string{"ETH", "USDC"}},
		{[]string{}, []string{"ETH", "WETH", "USDC", "DAI", "USDT", "WBTC", "stETH", "wstETH", "rETH"}},
	} {
		m.calls = nil
		result, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: acct, Asset: "DAI", Assets: tc.assets})
		if err != nil {
			t.Fatal(err)
		}
		var assets []string
		for _, balance := range result.Balances {
			assets = append(assets, balance.Asset)
		}
		if !slices.Equal(assets, tc.want) {
			t.Errorf("assets %v returned %v, want %v", tc.assets, assets, tc.want)
		}
		if len(m.calls) < 3 || m.calls[0] != "eth_chainId" || slices.Contains(m.calls[1:], "eth_chainId") {
			t.Errorf("expected one read pass, got %v", m.calls)
		}
	}

	m.calls = nil
	if _, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: acct, Assets: []string{"ETH", "UNKNOWN"}}); !errors.Is(err, ErrRefused) {
		t.Fatalf("unsupported asset err = %v, want ErrRefused", err)
	}
	if len(m.calls) != 0 {
		t.Fatalf("unsupported asset triggered RPC calls %v", m.calls)
	}
	if _, err := svc.Balance(context.Background(), acct, "UNKNOWN"); !errors.Is(err, ErrRefused) {
		t.Fatalf("unknown asset err = %v, want ErrRefused", err)
	}
	if _, err := svc.Balance(context.Background(), core.Address{}, "ETH"); !errors.Is(err, ErrRefused) {
		t.Fatalf("zero account err = %v, want ErrRefused", err)
	}
}

func TestExplainTxVerifiedAndERC20Decoded(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	key, _ := crypto.GenerateKey()
	sender := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	recip, _ := core.ParseAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")

	pl, err := build.ERC20(core.Anvil, sender, usdc.Address, recip, core.UnitsFromUint64(25_000_000))
	if err != nil {
		t.Fatal(err)
	}
	tx := signTx(t, key, 31337, 1, common.Address(pl.To), big.NewInt(0), pl.Data)
	txHash := tx.Hash()
	rec := &types.Receipt{
		Type:              tx.Type(),
		Status:            types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 50_000,
		GasUsed:           50_000,
		TxHash:            txHash,
		BlockNumber:       big.NewInt(4),
		EffectiveGasPrice: big.NewInt(1_000_000_000),
		Logs:              []*types.Log{},
	}
	blockJSON, blockHash, recsRaw := makeBlockWithReceiptsJSON(t, 4, []*types.Transaction{tx}, []*types.Receipt{rec})
	rec.BlockHash = blockHash
	recRaw, _ := rec.MarshalJSON()

	txRaw, _ := tx.MarshalJSON()
	var txObj map[string]any
	_ = json.Unmarshal(txRaw, &txObj)
	txObj["blockHash"] = blockHash.Hex()
	txWithBlock, _ := json.Marshal(txObj)

	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getBlockByNumber":
			return blockJSON, nil
		case "eth_getBlockReceipts":
			return recsRaw, nil
		case "eth_getTransactionByHash":
			if args[0] == txHash.Hex() {
				return txWithBlock, nil
			}
			return json.RawMessage(`null`), nil
		case "eth_getTransactionReceipt":
			return recRaw, nil
		}
		return nil, rpc.ErrMethod
	}}

	reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
	svc := &Service{Reader: reader, RPC: m, Registry: reg}

	res, err := svc.ExplainTx(context.Background(), [32]byte(txHash))
	if err != nil {
		t.Fatalf("ExplainTx: %v", err)
	}
	if len(res.Transactions) != 1 {
		t.Fatalf("len(Transactions) = %d, want 1", len(res.Transactions))
	}
	got := res.Transactions[0]
	if got.From != sender || got.To != recip || got.Asset != "USDC" || got.Units.String() != "25000000" || got.Block != 4 || !strings.Contains(got.Status, "confirmed") {
		t.Fatalf("unexpected ExplainTx item: %+v", got)
	}
	if got.FeeWei == nil || got.FeeWei.String() != "50000000000000" {
		t.Fatalf("fee = %v, want 50000000000000 wei", got.FeeWei)
	}
	if !slices.Contains(res.Counterparties, sender) || !slices.Contains(res.Counterparties, recip) {
		t.Fatalf("Counterparties = %v, want sender and recip", res.Counterparties)
	}

	received, err := svc.Execute(context.Background(), Request{Kind: KindExplainTx, Hash: txHash, Account: recip, OutgoingOnly: true})
	if err != nil || len(received.Transactions) != 0 {
		t.Fatalf("incoming transaction matched an outgoing lookup: %+v, %v", received, err)
	}

	// Unknown tx hash returns ErrNotFound.
	if _, err := svc.ExplainTx(context.Background(), [32]byte{1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown tx err = %v, want ErrNotFound", err)
	}
	// Zero hash refused.
	if _, err := svc.ExplainTx(context.Background(), [32]byte{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("zero hash err = %v, want ErrRefused", err)
	}

	rec.TransactionIndex = 1
	recRaw, _ = rec.MarshalJSON()
	if _, err := svc.ExplainTx(context.Background(), txHash); !errors.Is(err, read.ErrInconsistent) {
		t.Fatalf("receipt position outside its block: %v, want ErrInconsistent", err)
	}
}

func TestActivityBounded64Blocks20TxsCounterpartiesAndHeliosChunk(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	userKey, _ := crypto.GenerateKey()
	userAddr := core.Address(crypto.PubkeyToAddress(userKey.PublicKey))
	peerKey, _ := crypto.GenerateKey()
	peerAddr := core.Address(crypto.PubkeyToAddress(peerKey.PublicKey))
	recip1, _ := core.ParseAddress("0x1111111111111111111111111111111111111111")
	recip2, _ := core.ParseAddress("0x2222222222222222222222222222222222222222")

	// Build 100 blocks (0..99). Put transactions in blocks 99, 98, and block 10 (outside 64-block window!).
	// Block 99: outgoing ERC-20 transfer to recip1 + EIP-7702 batch paying recip2 + incoming ETH from peerAddr.
	erc20Leg, _ := build.ERC20(core.Anvil, userAddr, usdc.Address, recip1, core.UnitsFromUint64(1_000_000))
	txOutERC20 := signTx(t, userKey, 31337, 0, common.Address(erc20Leg.To), big.NewInt(0), erc20Leg.Data)

	ethLeg1, _ := build.ETH(core.Anvil, userAddr, recip2, core.UnitsFromUint64(500))
	ethLeg2, _ := build.ETH(core.Anvil, userAddr, recip1, core.UnitsFromUint64(600))
	batchPl, _ := build.Batch(core.Anvil, userAddr, []chain.Payload{ethLeg1, ethLeg2})
	txBatch := signTx(t, userKey, 31337, 1, common.Address(batchPl.To), big.NewInt(0), batchPl.Data)

	txInETH := signTx(t, peerKey, 31337, 0, common.Address(userAddr), big.NewInt(777), nil)

	blocks := make(map[string]json.RawMessage)
	var parent common.Hash
	for n := uint64(0); n <= 99; n++ {
		var txs []*types.Transaction
		if n == 99 {
			txs = []*types.Transaction{txOutERC20, txBatch, txInETH}
		} else if n == 10 {
			// Outside latest 64 blocks (36..99): must NEVER be scanned!
			txs = []*types.Transaction{signTx(t, userKey, 31337, 9, common.HexToAddress("0x9999999999999999999999999999999999999999"), big.NewInt(1), nil)}
		}
		raw, hash := makeBlockJSON(t, n, txs, parent)
		blocks[hexutil.EncodeUint64(n)] = raw
		parent = hash
	}

	var scannedMu sync.Mutex
	var scannedBlocks []string
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionReceipt":
			return json.RawMessage(`null`), nil
		case "eth_getBlockByNumber":
			tag := args[0].(string)
			if tag == "latest" {
				return blocks[hexutil.EncodeUint64(99)], nil
			}
			if len(args) > 1 && args[1] == true {
				scannedMu.Lock()
				scannedBlocks = append(scannedBlocks, tag)
				scannedMu.Unlock()
			}
			return blocks[tag], nil
		}
		return nil, rpc.ErrMethod
	}}

	reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
	svc := &Service{Reader: reader, RPC: m, Registry: reg}

	res, err := svc.Activity(context.Background(), userAddr)
	if err != nil {
		t.Fatalf("Activity: %v", err)
	}
	if !res.Truncated {
		t.Fatal("expected Truncated=true for 100-block chain")
	}
	if len(scannedBlocks) != int(MaxActivityBlocks) {
		t.Fatalf("scanned %d blocks, want %d", len(scannedBlocks), MaxActivityBlocks)
	}
	if len(res.Transactions) != 3 {
		t.Fatalf("len(Transactions) = %d, want 3", len(res.Transactions))
	}
	// Counterparties must contain recip1, recip2, peerAddr, and NEVER userAddr or USDC contract!
	for _, wantCP := range []core.Address{recip1, recip2, peerAddr} {
		if !slices.Contains(res.Counterparties, wantCP) {
			t.Errorf("Counterparties %v missing %s", res.Counterparties, wantCP)
		}
	}
	if slices.Contains(res.Counterparties, userAddr) || slices.Contains(res.Counterparties, usdc.Address) {
		t.Errorf("Counterparties %v should not contain self or token contract", res.Counterparties)
	}
	if !strings.Contains(res.Display(), "latest 64 blocks") {
		t.Fatalf("Display missing truncation notice: %s", res.Display())
	}

	result, err := svc.Execute(context.Background(), Request{
		Kind: KindActivity, Account: recip1, Counterparty: recip2,
		Since: time.Unix(1_700_001_188, 0),
	})
	if err != nil || len(result.Transactions) != 0 {
		t.Fatalf("two recipients in one batch matched as counterparties: %+v, %v", result, err)
	}

	// Test 20-tx cap: put 25 matching txs in head block -> stops at exactly 20 and sets Truncated=true.
	manyTxs := make([]*types.Transaction, 25)
	for i := range manyTxs {
		manyTxs[i] = signTx(t, userKey, 31337, uint64(i), common.Address(recip1), big.NewInt(1), nil)
	}
	head25, _ := makeBlockJSON(t, 5, manyTxs)
	m25 := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionReceipt":
			return json.RawMessage(`null`), nil
		case "eth_getBlockByNumber":
			return head25, nil
		default:
			return nil, rpc.ErrMethod
		}
	}}
	r25, _ := read.NewReader(m25, core.Anvil, read.ProfileOptions{})
	res25, err := (&Service{Reader: r25, RPC: m25, Registry: reg}).Activity(context.Background(), userAddr)
	if err != nil {
		t.Fatalf("Activity(25 txs): %v", err)
	}
	if len(res25.Transactions) != MaxActivityTxs || !res25.Truncated {
		t.Fatalf("25-tx block returned %d txs truncated=%v, want %d/true", len(res25.Transactions), res25.Truncated, MaxActivityTxs)
	}

	// Test Helios LogChunk enforcement when LogChunk < MaxActivityBlocks (e.g. LogChunk = 5).
	scannedBlocks = nil
	rHeliosSmall, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{LightClient: true, LogChunk: 5})
	resSmall, err := (&Service{Reader: rHeliosSmall, RPC: m, Registry: reg}).Activity(context.Background(), userAddr)
	if err != nil {
		t.Fatalf("Activity(LogChunk=5): %v", err)
	}
	if len(scannedBlocks) != 5 || !resSmall.Truncated {
		t.Fatalf("LogChunk=5 scanned %d blocks truncated=%v, want 5/true", len(scannedBlocks), resSmall.Truncated)
	}
}

func fixtureKey(t *testing.T, label string) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte(t.Name() + ":" + label)))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestActivityWindowFiltersAndExactFee(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	key := fixtureKey(t, "sender")
	account := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	otherKey := fixtureKey(t, "another sender")
	peer := core.Address{1}
	otherPeer := core.Address{2}
	payment := func(key *ecdsa.PrivateKey, nonce uint64, recipient core.Address) *types.Transaction {
		payload, err := build.ERC20(core.Anvil, account, usdc.Address, recipient, core.UnitsFromUint64(25))
		if err != nil {
			t.Fatal(err)
		}
		return signTx(t, key, 31337, nonce, common.Address(payload.To), big.NewInt(0), payload.Data)
	}
	want := payment(key, 2, peer)
	txs := []*types.Transaction{
		signTx(t, key, 0x7a69, 1, common.Address(peer), big.NewInt(1), nil),
		payment(key, 3, otherPeer),
		payment(otherKey, 1, peer),
		want,
	}
	block1, block1Hash := makeBlockJSON(t, 1, []*types.Transaction{payment(key, 0, peer)})
	receipts2 := make([]*types.Receipt, len(txs))
	cum := uint64(0)
	for i, tx := range txs {
		gas := uint64(36_000)
		if i == 3 {
			gas = 42_000
		}
		cum += gas
		receipts2[i] = &types.Receipt{
			Type: tx.Type(), Status: types.ReceiptStatusSuccessful, GasUsed: gas,
			CumulativeGasUsed: cum, EffectiveGasPrice: big.NewInt(1_000_000_000),
			TransactionIndex: uint(i), TxHash: tx.Hash(), BlockNumber: big.NewInt(2), Logs: []*types.Log{},
		}
	}
	block2, block2Hash, block2Recs := makeBlockWithReceiptsJSON(t, 2, txs, receipts2, block1Hash)
	block3, _ := makeBlockJSON(t, 3, []*types.Transaction{payment(key, 4, peer)}, block2Hash)
	receiptMissing := false
	forgedBlockHash := false
	forgedStatus := false
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getBlockReceipts":
			if receiptMissing {
				return json.RawMessage(`null`), nil
			}
			if forgedBlockHash {
				bad := *receipts2[3]
				bad.BlockHash = block1Hash
				bad.BlockNumber = big.NewInt(2)
				list := make([]*types.Receipt, len(receipts2))
				for i, r := range receipts2 {
					cp := *r
					cp.BlockHash = block2Hash
					cp.BlockNumber = big.NewInt(2)
					list[i] = &cp
				}
				list[3] = &bad
				return json.Marshal(list)
			}
			if forgedStatus {
				list := make([]*types.Receipt, len(receipts2))
				for i, r := range receipts2 {
					cp := *r
					cp.BlockHash = block2Hash
					cp.BlockNumber = big.NewInt(2)
					list[i] = &cp
				}
				list[3].Status = types.ReceiptStatusFailed
				return json.Marshal(list)
			}
			return block2Recs, nil
		case "eth_getTransactionReceipt":
			t.Fatalf("unexpected per-tx receipt read when eth_getBlockReceipts succeeded: %s", args[0])
		case "eth_getBlockByNumber":
			switch args[0] {
			case "latest", "0x3":
				return block3, nil
			case "0x2":
				return block2, nil
			case "0x1":
				return block1, nil
			}
		}
		return nil, rpc.ErrMethod
	}}
	reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
	svc := &Service{Reader: reader, RPC: m, Registry: reg}
	q := Request{
		Kind: KindActivity, Account: account, Asset: "usdc", Counterparty: peer,
		Since: time.Unix(1_700_000_024, 0), Until: time.Unix(1_700_000_036, 0),
	}
	result, err := svc.Execute(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if result.Incomplete || result.Truncated || len(result.Transactions) != 1 {
		t.Fatalf("expected one match with a covered window, got %+v", result)
	}
	got := result.Transactions[0]
	if got.Hash != want.Hash().Hex() || got.FeeWei == nil || got.FeeWei.String() != "42000000000000" ||
		!got.Time.Equal(q.Since) || got.Asset != "USDC" || !slices.Equal(result.Counterparties, []core.Address{peer}) {
		t.Fatalf("wrong activity evidence %+v, counterparties %v", got, result.Counterparties)
	}

	receiptMissing = true
	missing, err := svc.Execute(context.Background(), q)
	if err != nil || !missing.Incomplete || len(missing.Transactions) != 1 || missing.Transactions[0].FeeWei != nil {
		t.Fatalf("missing receipt gave a complete result: %+v, %v", missing, err)
	}
	receiptMissing = false
	forgedBlockHash = true
	if _, err := svc.Execute(context.Background(), q); !errors.Is(err, read.ErrInconsistent) {
		t.Fatalf("receipt from another block: %v, want ErrInconsistent", err)
	}
	forgedBlockHash = false
	forgedStatus = true
	if _, err := svc.Execute(context.Background(), q); !errors.Is(err, read.ErrInconsistent) {
		t.Fatalf("forged receipt status (receiptsRoot mismatch): %v, want ErrInconsistent", err)
	}
}

func TestActivityDirectedAccountAndMissingHistory(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	accountKey := fixtureKey(t, "account")
	peerKey := fixtureKey(t, "peer")
	account := core.Address(crypto.PubkeyToAddress(accountKey.PublicKey))
	peer := core.Address(crypto.PubkeyToAddress(peerKey.PublicKey))
	incoming := signTx(t, peerKey, 31337, 1, common.Address(account), big.NewInt(1), nil)
	outgoing := signTx(t, accountKey, 31337, 1, common.Address(peer), big.NewInt(1), nil)
	head, _ := makeBlockJSON(t, 1, []*types.Transaction{incoming, outgoing}, common.Hash{1})
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getBlockByNumber":
			if args[0] == "0x0" {
				return json.RawMessage(`null`), nil
			}
			return head, nil
		case "eth_getTransactionReceipt":
			return json.RawMessage(`null`), nil
		}
		return nil, rpc.ErrMethod
	}}
	reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
	svc := &Service{Reader: reader, RPC: m, Registry: reg}
	q := Request{Kind: KindActivity, Account: account, Counterparty: peer, OutgoingOnly: true}
	result, err := svc.Execute(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Incomplete || len(result.Transactions) != 1 || result.Transactions[0].Hash != outgoing.Hash().Hex() ||
		result.Transactions[0].FeeWei != nil || !slices.Equal(result.Counterparties, []core.Address{peer}) {
		t.Fatalf("expected one sent match in incomplete history, got %+v", result)
	}
}

func TestActivityInclusiveSinceCoversBlocksAtSameTime(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	key := fixtureKey(t, "sender")
	account := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	tx := signTx(t, key, 31337, 1, common.Address{1}, big.NewInt(1), nil)
	genesis, genesisHash := makeBlockJSON(t, 0, nil)
	const since = 1_700_000_012
	block, blockHash := makeBlockAtTimeJSON(t, 1, since, []*types.Transaction{tx}, genesisHash)
	head, _ := makeBlockAtTimeJSON(t, 2, since, nil, blockHash)
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionReceipt":
			return json.RawMessage(`null`), nil
		case "eth_getBlockByNumber":
			switch args[0] {
			case "latest", "0x2":
				return head, nil
			case "0x1":
				return block, nil
			case "0x0":
				return genesis, nil
			}
		}
		return nil, rpc.ErrMethod
	}}
	reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
	svc := &Service{Reader: reader, RPC: m, Registry: reg}
	result, err := svc.Execute(context.Background(), Request{Kind: KindActivity, Account: account, Since: time.Unix(since, 0)})
	if err != nil || len(result.Transactions) != 1 || result.Transactions[0].Hash != tx.Hash().Hex() {
		t.Fatalf("Since lost a block at the inclusive boundary: %+v, %v", result, err)
	}
}

func TestActivitySupplementsBoundedScanWithVerifiedReceipt(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	key := fixtureKey(t, "sender")
	account := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	peer := core.Address{1}
	older := signTx(t, key, 31337, 1, common.Address(peer), big.NewInt(1), nil)
	recent := signTx(t, key, 31337, 2, common.Address(peer), big.NewInt(1), nil)
	oldRec := &types.Receipt{
		Type: older.Type(), Status: types.ReceiptStatusSuccessful, GasUsed: 21_000,
		CumulativeGasUsed: 21_000, EffectiveGasPrice: big.NewInt(1_000_000_000), TxHash: older.Hash(), Logs: []*types.Log{},
	}
	recentRec := &types.Receipt{
		Type: recent.Type(), Status: types.ReceiptStatusSuccessful, GasUsed: 21_000,
		CumulativeGasUsed: 21_000, EffectiveGasPrice: big.NewInt(1_000_000_000), TxHash: recent.Hash(), Logs: []*types.Log{},
	}
	oldBlock, oldHash, oldRecs := makeBlockWithReceiptsJSON(t, 1, []*types.Transaction{older}, []*types.Receipt{oldRec})
	head, headHash, headRecs := makeBlockWithReceiptsJSON(t, 2, []*types.Transaction{recent}, []*types.Receipt{recentRec}, oldHash)
	oldTx := func() json.RawMessage {
		var body struct {
			Transactions []json.RawMessage `json:"transactions"`
		}
		if err := json.Unmarshal(oldBlock, &body); err != nil {
			t.Fatal(err)
		}
		return body.Transactions[0]
	}()
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getBlockByNumber":
			switch args[0] {
			case "latest", "0x2":
				return head, nil
			case "0x1":
				return oldBlock, nil
			}
		case "eth_getBlockReceipts":
			switch args[0] {
			case "0x1":
				return oldRecs, nil
			case "0x2":
				return headRecs, nil
			}
		case "eth_getTransactionByHash":
			switch args[0] {
			case older.Hash().Hex():
				return oldTx, nil
			case recent.Hash().Hex():
				t.Fatal("supplement fetched a transaction already found in the scan")
			}
			return json.RawMessage(`null`), nil
		case "eth_getTransactionReceipt":
			receipt := &types.Receipt{
				Type: older.Type(), Status: types.ReceiptStatusSuccessful, GasUsed: 21_000,
				CumulativeGasUsed: 21_000, EffectiveGasPrice: big.NewInt(1_000_000_000), Logs: []*types.Log{},
			}
			switch args[0] {
			case older.Hash().Hex():
				receipt.TxHash, receipt.BlockHash, receipt.BlockNumber = older.Hash(), oldHash, big.NewInt(1)
			case recent.Hash().Hex():
				receipt.TxHash, receipt.BlockHash, receipt.BlockNumber = recent.Hash(), headHash, big.NewInt(2)
			default:
				return json.RawMessage(`null`), nil
			}
			return receipt.MarshalJSON()
		}
		return nil, rpc.ErrMethod
	}}
	reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{LogChunk: 1})
	svc := &Service{Reader: reader, RPC: m, Registry: reg}
	q := Request{
		Kind: KindActivity, Account: account, Counterparty: peer, Asset: "eth", OutgoingOnly: true,
		Since: time.Unix(1_700_000_012, 0), ReceiptHashes: [][32]byte{older.Hash(), older.Hash(), recent.Hash(), {3}},
	}
	result, err := svc.Execute(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Incomplete || len(result.Transactions) != 2 || result.Transactions[0].Hash != recent.Hash().Hex() ||
		result.Transactions[1].Hash != older.Hash().Hex() || result.Transactions[1].FeeWei == nil ||
		result.Transactions[1].FeeWei.String() != "21000000000000" || !slices.Equal(result.Counterparties, []core.Address{peer}) {
		t.Fatalf("unexpected supplemented result %+v", result)
	}
	q.ReceiptHashes = [][32]byte{older.Hash()}
	q.Counterparty = core.Address{2}
	result, err = svc.Execute(context.Background(), q)
	if err != nil || len(result.Transactions) != 0 || !result.Incomplete {
		t.Fatalf("supplement bypassed activity predicates: %+v, %v", result, err)
	}
}

func signUnprotected(t *testing.T, key *ecdsa.PrivateKey, to common.Address, data []byte) *types.Transaction {
	t.Helper()
	tx := types.NewTx(&types.LegacyTx{Nonce: 0, GasPrice: big.NewInt(1_000_000_000), Gas: 100_000, To: &to, Value: big.NewInt(1), Data: data})
	signed, err := types.SignTx(tx, types.HomesteadSigner{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// A stranger's legacy transaction without a chain ID (still valid on Sepolia)
// is skipped; it used to fail the whole activity read with ErrWrongChain. One
// that involves the account, also only through its calldata, is still refused.
func TestActivitySkipsStrangersUnprotectedTx(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	userKey := fixtureKey(t, "user")
	userAddr := core.Address(crypto.PubkeyToAddress(userKey.PublicKey))
	strangerKey := fixtureKey(t, "stranger")
	other := common.HexToAddress("0x3333333333333333333333333333333333333333")

	run := func(head []*types.Transaction) (Result, error) {
		blocks := map[string]json.RawMessage{}
		var parent common.Hash
		for n := uint64(0); n < 5; n++ {
			b, hash := makeBlockJSON(t, n, nil, parent)
			blocks[hexutil.EncodeUint64(n)] = b
			parent = hash
		}
		headRecs := make([]*types.Receipt, len(head))
		var cumGas uint64
		for i, tx := range head {
			cumGas += tx.Gas()
			headRecs[i] = &types.Receipt{
				Type: tx.Type(), Status: types.ReceiptStatusSuccessful, GasUsed: tx.Gas(),
				CumulativeGasUsed: cumGas, EffectiveGasPrice: big.NewInt(1_000_000_000),
				TransactionIndex: uint(i), TxHash: tx.Hash(), BlockNumber: big.NewInt(5), Logs: []*types.Log{},
			}
		}
		raw, blockHash, headRecsRaw := makeBlockWithReceiptsJSON(t, 5, head, headRecs, parent)
		blocks[hexutil.EncodeUint64(5)] = raw
		m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
			switch method {
			case "eth_chainId":
				return json.RawMessage(`"0x7a69"`), nil
			case "eth_getBlockByNumber":
				tag := args[0].(string)
				if tag == "latest" {
					return blocks[hexutil.EncodeUint64(5)], nil
				}
				return blocks[tag], nil
			case "eth_getBlockReceipts":
				return headRecsRaw, nil
			case "eth_getTransactionReceipt":
				for i, tx := range head {
					if tx.Hash().Hex() != args[0] {
						continue
					}
					receipt := *headRecs[i]
					receipt.BlockHash = blockHash
					return receipt.MarshalJSON()
				}
			}
			return nil, rpc.ErrMethod
		}}
		reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
		return (&Service{Reader: reader, RPC: m, Registry: reg}).Activity(context.Background(), userAddr)
	}

	mine := signTx(t, userKey, 31337, 0, other, big.NewInt(5), nil)
	res, err := run([]*types.Transaction{signUnprotected(t, strangerKey, other, nil), mine})
	if err != nil || len(res.Transactions) != 1 || res.Transactions[0].Hash != mine.Hash().Hex() {
		t.Fatalf("stranger's unprotected tx: res=%+v err=%v, want only the account's tx and no error", res.Transactions, err)
	}
	if _, err := run([]*types.Transaction{signUnprotected(t, userKey, other, nil)}); !errors.Is(err, read.ErrWrongChain) {
		t.Fatalf("own unprotected tx: err=%v, want read.ErrWrongChain", err)
	}
	if _, err := run([]*types.Transaction{signUnprotected(t, strangerKey, common.Address(userAddr), nil)}); !errors.Is(err, read.ErrWrongChain) {
		t.Fatalf("unprotected tx to the account: err=%v, want read.ErrWrongChain", err)
	}
	transfer, err := build.ERC20(core.Anvil, core.Address(crypto.PubkeyToAddress(strangerKey.PublicKey)), usdc.Address, userAddr, core.UnitsFromUint64(25))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run([]*types.Transaction{signUnprotected(t, strangerKey, common.Address(transfer.To), transfer.Data)}); !errors.Is(err, read.ErrWrongChain) {
		t.Fatalf("unprotected token transfer to the account: err=%v, want read.ErrWrongChain", err)
	}
}

func TestActivityRejectsBodyOmissionAndWrongAncestry(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	key := fixtureKey(t, "sender")
	account := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	tx := signTx(t, key, 31337, 1, common.Address{1}, big.NewInt(1), nil)
	secondTx := signTx(t, key, 31337, 2, common.Address{1}, big.NewInt(1), nil)
	parent, parentHash := makeBlockJSON(t, 1, []*types.Transaction{tx, secondTx})
	head, _ := makeBlockJSON(t, 2, nil, parentHash)
	orphan, _ := makeBlockJSON(t, 1, nil)
	var stub map[string]json.RawMessage
	if err := json.Unmarshal(parent, &stub); err != nil {
		t.Fatal(err)
	}
	var txs []json.RawMessage
	if err := json.Unmarshal(stub["transactions"], &txs); err != nil {
		t.Fatal(err)
	}
	stub["transactions"], _ = json.Marshal(txs[:1])
	omittedBody, _ := json.Marshal(stub)

	for name, bad := range map[string]json.RawMessage{"orphan": orphan, "omitted trailing transaction": omittedBody} {
		t.Run(name, func(t *testing.T) {
			m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
				switch method {
				case "eth_chainId":
					return json.RawMessage(`"0x7a69"`), nil
				case "eth_getBlockByNumber":
					switch args[0] {
					case "latest", "0x2":
						return head, nil
					case "0x1":
						return bad, nil
					default:
						return json.RawMessage(`null`), nil
					}
				}
				return nil, rpc.ErrMethod
			}}
			reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
			svc := &Service{Reader: reader, RPC: m, Registry: reg}
			if _, err := svc.Activity(context.Background(), account); !errors.Is(err, read.ErrInconsistent) {
				t.Fatalf("expected ErrInconsistent, got %v", err)
			}
		})
	}
}

func TestExplainTxCannotUseReceiptAbovePinnedHead(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	key := fixtureKey(t, "sender")
	tx := signTx(t, key, 31337, 1, common.Address{1}, big.NewInt(1), nil)
	block1, block1Hash := makeBlockJSON(t, 1, nil)
	receipt := &types.Receipt{
		Type: tx.Type(), Status: types.ReceiptStatusSuccessful, GasUsed: 21_000, CumulativeGasUsed: 21_000,
		EffectiveGasPrice: big.NewInt(1_000_000_000), TxHash: tx.Hash(), BlockNumber: big.NewInt(2), Logs: []*types.Log{},
	}
	block2, block2Hash, block2Recs := makeBlockWithReceiptsJSON(t, 2, []*types.Transaction{tx}, []*types.Receipt{receipt}, block1Hash)
	receipt.BlockHash = block2Hash
	var body struct {
		Transactions []json.RawMessage `json:"transactions"`
	}
	if err := json.Unmarshal(block2, &body); err != nil {
		t.Fatal(err)
	}
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getTransactionByHash":
			return body.Transactions[0], nil
		case "eth_getTransactionReceipt":
			return receipt.MarshalJSON()
		case "eth_getBlockReceipts":
			return block2Recs, nil
		case "eth_getBlockByNumber":
			if args[0] == "0x2" {
				return block2, nil
			}
			return block1, nil
		}
		return nil, rpc.ErrMethod
	}}
	reader, _ := read.NewReader(m, core.Anvil, read.ProfileOptions{})
	svc := &Service{Reader: reader, RPC: m, Registry: reg}
	if _, err := svc.ExplainTx(context.Background(), tx.Hash()); !errors.Is(err, read.ErrInconsistent) {
		t.Fatalf("receipt above pinned head: %v, want ErrInconsistent", err)
	}
}

func TestTransferLogsRespectsHelios500BlockChunks(t *testing.T) {
	reg, _ := registry.Load(core.Sepolia)
	usdc, _ := reg.BySymbol("USDC")
	acct, _ := core.ParseAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	sender, _ := core.ParseAddress("0x1111111111111111111111111111111111111111")

	var ranges [][2]uint64
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		if method != "eth_getLogs" {
			return nil, rpc.ErrMethod
		}
		f := args[0].(map[string]any)
		lo, _ := hexutil.DecodeUint64(f["fromBlock"].(string))
		hi, _ := hexutil.DecodeUint64(f["toBlock"].(string))
		ranges = append(ranges, [2]uint64{lo, hi})
		if lo == 1000 {
			amt := make([]byte, 32)
			amt[31] = 42
			lg := []types.Log{{
				Address:     common.Address(usdc.Address),
				Topics:      []common.Hash{common.Hash(registry.TopicTransfer), common.BytesToHash(sender[:]), common.BytesToHash(acct[:])},
				Data:        amt,
				BlockNumber: 1200,
				TxHash:      common.HexToHash("0x" + strings.Repeat("aa", 32)),
			}}
			return json.Marshal(lg)
		}
		return json.RawMessage(`[]`), nil
	}}

	// Helios LightClient defaults LogChunk to 500 -> range [1000, 2100] splits into 3 chunks: [1000,1499], [1500,1999], [2000,2100].
	heliosReader, _ := read.NewReader(m, core.Sepolia, read.ProfileOptions{LightClient: true})
	svc := &Service{Reader: heliosReader, RPC: m, Registry: reg}
	logs, err := svc.TransferLogs(context.Background(), acct, 1000, 2100)
	if err != nil {
		t.Fatalf("TransferLogs: %v", err)
	}
	wantRanges := [][2]uint64{{1000, 1499}, {1500, 1999}, {2000, 2100}}
	if !slices.Equal(ranges, wantRanges) {
		t.Fatalf("Helios log ranges = %v, want %v", ranges, wantRanges)
	}
	if len(logs) != 1 || logs[0].Amount.String() != "42" || logs[0].From != sender || logs[0].To != acct ||
		logs[0].TxHash != "0x"+hex.EncodeToString(common.HexToHash("0x"+strings.Repeat("aa", 32)).Bytes()) {
		t.Fatalf("unexpected TransferLogs: %+v", logs)
	}
}

// tokenCodeService answers balance reads on chainID. Every balance is 1 base unit, every
// token reports its registry decimals, and code decides what eth_getCode says for a token.
func tokenCodeService(t *testing.T, chainID core.ChainID, code func(addr string) (json.RawMessage, error)) (*Service, registry.Registry) {
	t.Helper()
	reg, err := registry.Load(chainID)
	if err != nil {
		t.Fatal(err)
	}
	blockJSON, _ := makeBlockJSON(t, 10, nil)
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"` + chainID.Hex() + `"`), nil
		case "eth_getBlockByNumber":
			return blockJSON, nil
		case "eth_getBalance":
			return json.RawMessage(`"0x1"`), nil
		case "eth_getCode":
			return code(args[0].(string))
		case "eth_call":
			callObj := args[0].(map[string]any)
			if strings.HasPrefix(callObj["data"].(string), "0x313ce567") {
				addr, _ := core.ParseAddress(callObj["to"].(string))
				tok, _ := reg.ByAddress(addr)
				return json.RawMessage(`"0x` + strings.Repeat("0", 62) + hex.EncodeToString([]byte{tok.Decimals}) + `"`), nil
			}
			return json.RawMessage(`"0x` + strings.Repeat("0", 63) + `1"`), nil
		}
		return nil, rpc.ErrMethod
	}}
	reader, err := read.NewReader(m, chainID, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return &Service{Reader: reader, RPC: m, Registry: reg}, reg
}

var (
	codePresent = json.RawMessage(`"0x6000"`)
	codeAbsent  = json.RawMessage(`"0x"`)
)

func balanceSymbols(r Result) []string {
	var out []string
	for _, b := range r.Balances {
		out = append(out, b.Asset)
	}
	return out
}

func TestBalanceQueryLeavesOutUndeployedTokensOnlyInMultiAssetAnvilReads(t *testing.T) {
	acct, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")
	regAnvil, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	dai, _ := regAnvil.BySymbol("DAI")
	svc, reg := tokenCodeService(t, core.Anvil, func(addr string) (json.RawMessage, error) {
		if strings.EqualFold(addr, dai.Address.LowerHex()) {
			return codeAbsent, nil
		}
		return codePresent, nil
	})

	all, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: acct, Assets: []string{}})
	if err != nil {
		t.Fatalf("multi-asset read with an undeployed token: %v", err)
	}
	if len(all.Balances) != len(reg.Tokens())-1 || slices.Contains(balanceSymbols(all), "DAI") {
		t.Fatalf("balances %v, want every token except the undeployed one", balanceSymbols(all))
	}
	// The token that was left out is named, so the answer tells "not deployed" from "not asked".
	if !slices.Equal(all.NotDeployed, []string{"DAI"}) {
		t.Fatalf("NotDeployed = %v, want [DAI]", all.NotDeployed)
	}

	// A token the request names is marked in the same way when a second asset is asked.
	two, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: acct, Assets: []string{"ETH", "DAI"}})
	if err != nil || !slices.Equal(balanceSymbols(two), []string{"ETH"}) || !slices.Equal(two.NotDeployed, []string{"DAI"}) {
		t.Fatalf("read of ETH and DAI: balances %v, NotDeployed %v, err %v", balanceSymbols(two), two.NotDeployed, err)
	}
	deployed, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: acct, Assets: []string{"ETH", "USDC"}})
	if err != nil || len(deployed.NotDeployed) != 0 {
		t.Fatalf("read of deployed tokens: NotDeployed %v, err %v", deployed.NotDeployed, err)
	}

	// A read of the one token fails closed, however the request spells it.
	for _, req := range []Request{
		{Kind: KindBalance, Account: acct, Asset: "DAI"},
		{Kind: KindBalance, Account: acct, Assets: []string{"DAI"}},
		{Kind: KindBalance, Account: acct, Assets: []string{"DAI", "dai"}},
	} {
		if res, err := svc.Execute(context.Background(), req); !errors.Is(err, read.ErrToken) || len(res.Balances) != 0 {
			t.Fatalf("a read of the one undeployed token gave %v and %v, want read.ErrToken", balanceSymbols(res), err)
		}
	}
}

// The skip exists for a local Anvil chain only. On Sepolia a listed token without code is a
// wrong registry or a wrong node, and the whole read fails.
func TestBalanceQueryDoesNotSkipUndeployedTokensOnSepolia(t *testing.T) {
	acct, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")
	svc, reg := tokenCodeService(t, core.Sepolia, func(string) (json.RawMessage, error) { return codeAbsent, nil })
	if len(reg.Tokens()) < 2 {
		t.Fatalf("the Sepolia registry has %d tokens, and the test needs a read of several", len(reg.Tokens()))
	}
	res, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: acct, Assets: []string{}})
	if !errors.Is(err, read.ErrToken) || len(res.Balances) != 0 || len(res.NotDeployed) != 0 {
		t.Fatalf("a Sepolia read of several assets gave %v, NotDeployed %v, err %v, want read.ErrToken", balanceSymbols(res), res.NotDeployed, err)
	}
}

// A code read that fails says nothing about the token. It must not turn into "not deployed".
func TestBalanceQueryFailsWhenTheCodeReadFails(t *testing.T) {
	acct, _ := core.ParseAddress("0x52908400098527886E0F7030069857D2E4169EE7")
	regAnvil, err := registry.Load(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	dai, _ := regAnvil.BySymbol("DAI")
	errNode := errors.New("node refused the code read")
	svc, _ := tokenCodeService(t, core.Anvil, func(addr string) (json.RawMessage, error) {
		if strings.EqualFold(addr, dai.Address.LowerHex()) {
			return nil, errNode
		}
		return codePresent, nil
	})
	res, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: acct, Assets: []string{}})
	if err == nil || len(res.Balances) != 0 || len(res.NotDeployed) != 0 {
		t.Fatalf("a failed code read gave balances %v, NotDeployed %v, err %v, want an error", balanceSymbols(res), res.NotDeployed, err)
	}

	// An answer that is not hex is a failed read too.
	svc, _ = tokenCodeService(t, core.Anvil, func(addr string) (json.RawMessage, error) {
		if strings.EqualFold(addr, dai.Address.LowerHex()) {
			return json.RawMessage(`"none"`), nil
		}
		return codePresent, nil
	})
	if res, err := svc.Execute(context.Background(), Request{Kind: KindBalance, Account: acct, Assets: []string{}}); err == nil || len(res.NotDeployed) != 0 {
		t.Fatalf("a malformed code answer gave NotDeployed %v, err %v, want an error", res.NotDeployed, err)
	}
}
