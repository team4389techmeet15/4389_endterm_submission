package session

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type recordingJournal struct {
	mu      sync.Mutex
	records []egress.AttemptRecord
}

func (j *recordingJournal) BeginEgressAttempt(_ context.Context, rec egress.AttemptRecord) error {
	j.mu.Lock()
	j.records = append(j.records, rec)
	j.mu.Unlock()
	return nil
}

func (j *recordingJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func (j *recordingJournal) purposes() []egress.Purpose {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]egress.Purpose, len(j.records))
	for i, r := range j.records {
		out[i] = r.Purpose
	}
	return out
}

type fakeReadCaller struct {
	mu              sync.Mutex
	nonce           uint64
	balanceWei      *big.Int
	baseFeeWei      *big.Int
	priorityFeeWei  *big.Int
	gasEstimate     uint64
	seenNonceTags   []string
	seenBalanceTags []string
}

func (f *fakeReadCaller) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch method {
	case "eth_getTransactionCount":
		if len(args) >= 2 {
			if tag, ok := args[1].(string); ok {
				f.seenNonceTags = append(f.seenNonceTags, tag)
			}
		}
		return json.Marshal(hexutil.EncodeUint64(f.nonce))
	case "eth_getBalance":
		if len(args) >= 2 {
			if tag, ok := args[1].(string); ok {
				f.seenBalanceTags = append(f.seenBalanceTags, tag)
			}
		}
		return json.Marshal(hexutil.EncodeBig(f.balanceWei))
	case "eth_maxPriorityFeePerGas":
		return json.Marshal(hexutil.EncodeBig(f.priorityFeeWei))
	case "eth_estimateGas":
		return json.Marshal(hexutil.EncodeUint64(f.gasEstimate))
	case "eth_getBlockByNumber":
		hdr := &types.Header{
			ParentHash:  common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
			UncleHash:   types.EmptyUncleHash,
			Root:        types.EmptyRootHash,
			TxHash:      types.EmptyTxsHash,
			ReceiptHash: types.EmptyReceiptsHash,
			Difficulty:  big.NewInt(0),
			Number:      big.NewInt(100),
			GasLimit:    30_000_000,
			Time:        1_750_000_000,
			BaseFee:     new(big.Int).Set(f.baseFeeWei),
		}
		raw, err := json.Marshal(hdr)
		if err != nil {
			return nil, err
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		m["hash"] = hdr.Hash().Hex()
		return json.Marshal(m)
	default:
		return nil, errors.New("unexpected method: " + method)
	}
}

func makeTestOwnerKey(t *testing.T) (*ecdsa.PrivateKey, core.Address) {
	t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return priv, core.Address(crypto.PubkeyToAddress(priv.PublicKey))
}

func makeSignedRedemptionPayload(
	t *testing.T,
	chainID core.ChainID,
	ownerPriv *ecdsa.PrivateKey,
	owner core.Address,
	delegate core.Address,
	recipient core.Address,
	amtWei uint64,
) chain.Payload {
	t.Helper()
	nonce := core.UnitsFromUint64(0)
	salt := core.UnitsFromUint64(42)
	g := build.Grant{
		Owner:      owner,
		Session:    delegate,
		Recipients: []core.Address{recipient},
		Total:      core.UnitsFromUint64(amtWei * 10),
		Start:      1_700_000_000,
		Expiry:     1_800_000_000,
		Nonce:      &nonce,
		Salt:       &salt,
	}
	del, err := g.Delegation()
	if err != nil {
		t.Fatalf("g.Delegation: %v", err)
	}
	digest := del.SigningHash(chainID)
	sig, err := crypto.Sign(digest[:], ownerPriv)
	if err != nil {
		t.Fatalf("crypto.Sign: %v", err)
	}
	sig[64] += 27
	del.Signature = sig

	pay, err := build.ETH(chainID, owner, recipient, core.UnitsFromUint64(amtWei))
	if err != nil {
		t.Fatalf("build.ETH: %v", err)
	}
	pl, err := build.Redeem(g, del, pay)
	if err != nil {
		t.Fatalf("build.Redeem: %v", err)
	}
	return pl
}

type broadcastHarness struct {
	server    *httptest.Server
	endpoint  *egress.RPCEndpoint
	client    *rpc.BroadcastClient
	journal   *recordingJournal
	mu        sync.Mutex
	sentTxs   []*types.Transaction
	lieOnHash bool
}

func newBroadcastHarness(t *testing.T) *broadcastHarness {
	t.Helper()
	h := &broadcastHarness{journal: &recordingJournal{}}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string   `json:"jsonrpc"`
			ID      uint64   `json:"id"`
			Method  string   `json:"method"`
			Params  []string `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Method != "eth_sendRawTransaction" || len(req.Params) != 1 {
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}
		rawBytes, err := hex.DecodeString(strings.TrimPrefix(req.Params[0], "0x"))
		if err != nil {
			http.Error(w, "bad hex", http.StatusBadRequest)
			return
		}
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(rawBytes); err != nil {
			http.Error(w, "bad rlp", http.StatusBadRequest)
			return
		}
		h.mu.Lock()
		h.sentTxs = append(h.sentTxs, tx)
		lie := h.lieOnHash
		h.mu.Unlock()

		hashHex := tx.Hash().Hex()
		if lie {
			hashHex = common.HexToHash("0xdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef").Hex()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  hashHex,
		})
	}))

	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  h.server.URL,
		Journal: h.journal,
	}, egress.PurposeBroadcast)
	if err != nil {
		h.server.Close()
		t.Fatalf("NewRPCEndpointWithPurpose: %v", err)
	}
	bc, err := rpc.NewBroadcast(ep)
	if err != nil {
		ep.Close()
		h.server.Close()
		t.Fatalf("rpc.NewBroadcast: %v", err)
	}
	h.endpoint = ep
	h.client = bc
	t.Cleanup(func() {
		ep.Close()
		h.server.Close()
	})
	return h
}

func (h *broadcastHarness) txs() []*types.Transaction {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*types.Transaction(nil), h.sentTxs...)
}

func TestKeyManagerCreateLoadDeleteAndZeroing(t *testing.T) {
	ctx := context.Background()
	mem := secrets.NewMemoryStore()
	km, err := NewKeyManager(mem)
	if err != nil {
		t.Fatalf("NewKeyManager: %v", err)
	}

	_, owner1 := makeTestOwnerKey(t)
	_, owner2 := makeTestOwnerKey(t)

	// Logical ref must satisfy secrets.ValidateID and be distinct per (chainID, owner).
	refSep1 := SessionSecretRef(core.Sepolia, owner1)
	refAnv1 := SessionSecretRef(core.Anvil, owner1)
	refSep2 := SessionSecretRef(core.Sepolia, owner2)
	if err := secrets.ValidateID(refSep1); err != nil {
		t.Fatalf("SessionSecretRef failed ValidateID: %v", err)
	}
	if refSep1 == refAnv1 || refSep1 == refSep2 {
		t.Fatalf("expected distinct refs per (chainID, owner), got %q %q %q", refSep1, refAnv1, refSep2)
	}
	scope := SessionSecretScope(core.Sepolia, owner1)
	if !strings.HasPrefix(scope, "session-delegate:11155111:0x") {
		t.Fatalf("unexpected SessionSecretScope: %q", scope)
	}

	// Mainnet must be refused.
	if _, err := km.Create(ctx, core.Mainnet, owner1); !errors.Is(err, core.ErrMainnetRefused) {
		t.Fatalf("Create(Mainnet) = %v, want ErrMainnetRefused", err)
	}

	// Create, duplicate create refusal, Address load, CreateOrLoad idempotence.
	addr, err := km.Create(ctx, core.Sepolia, owner1)
	if err != nil || addr.IsZero() {
		t.Fatalf("Create: addr=%s err=%v", addr, err)
	}
	if _, err := km.Create(ctx, core.Sepolia, owner1); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("duplicate Create = %v, want ErrKeyExists", err)
	}
	loaded, err := km.Address(ctx, core.Sepolia, owner1)
	if err != nil || loaded != addr {
		t.Fatalf("Address: got %s err=%v, want %s", loaded, err, addr)
	}
	loaded2, created, err := km.CreateOrLoad(ctx, core.Sepolia, owner1)
	if err != nil || created || loaded2 != addr {
		t.Fatalf("CreateOrLoad existing: addr=%s created=%v err=%v", loaded2, created, err)
	}

	// Verify key zeroing inside withPrivateKey: both raw scalar words and priv.D are wiped on return.
	var capturedD *big.Int
	var capturedWords []big.Word
	if err := km.withPrivateKey(ctx, core.Sepolia, owner1, "", func(a core.Address, priv *ecdsa.PrivateKey) error {
		if a != addr {
			t.Fatalf("withPrivateKey addr = %s, want %s", a, addr)
		}
		if priv.D.Sign() <= 0 {
			t.Fatal("expected positive private scalar during callback")
		}
		capturedD = priv.D
		capturedWords = priv.D.Bits()
		return nil
	}); err != nil {
		t.Fatalf("withPrivateKey: %v", err)
	}
	if capturedD.Sign() != 0 {
		t.Fatalf("private scalar D was not zeroed after callback: %s", capturedD)
	}
	for i, w := range capturedWords {
		if w != 0 {
			t.Fatalf("private scalar backing word[%d] was not zeroed: %x", i, w)
		}
	}

	// Delete removes secret from Keychain store cleanly.
	if err := km.Delete(ctx, core.Sepolia, owner1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	exists, err := km.Exists(ctx, core.Sepolia, owner1)
	if err != nil || exists {
		t.Fatalf("Exists after Delete = %v, %v; want false, nil", exists, err)
	}
	if _, err := km.Address(ctx, core.Sepolia, owner1); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Address after Delete = %v, want ErrKeyNotFound", err)
	}
}

func TestSignerNoncePersistenceAcrossSimulatedRestartZeroCollision(t *testing.T) {
	ctx := context.Background()
	memSecrets := secrets.NewMemoryStore()
	km, err := NewKeyManager(memSecrets)
	if err != nil {
		t.Fatal(err)
	}
	nonces := NewMemNonceStore()
	ownerPriv, owner := makeTestOwnerKey(t)
	_, recipient := makeTestOwnerKey(t)

	delegate, err := km.Create(ctx, core.Sepolia, owner)
	if err != nil {
		t.Fatal(err)
	}

	reader := &fakeReadCaller{
		nonce:          5,
		balanceWei:     new(big.Int).Mul(big.NewInt(5), big.NewInt(1e18)),
		baseFeeWei:     big.NewInt(10_000_000_000),
		priorityFeeWei: big.NewInt(1_000_000_000),
		gasEstimate:    120_000,
	}
	bh := newBroadcastHarness(t)

	// Instance 1 signs and broadcasts tx #1 at on-chain latest nonce 5.
	signer1, err := NewSigner(SignerConfig{
		Keys:      km,
		Nonces:    nonces,
		Reader:    reader,
		Broadcast: bh.client,
		Clock:     func() time.Time { return time.Unix(1_750_000_010, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	pl1 := makeSignedRedemptionPayload(t, core.Sepolia, ownerPriv, owner, delegate, recipient, 1_000_000_000_000_000)
	res1, err := signer1.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		RecordID:            "rec-1",
		ApprovalPayloadHash: pl1.Hash(),
		Payload:             pl1,
	})
	if err != nil {
		t.Fatalf("tx #1 SignAndBroadcastRedemption: %v", err)
	}
	if res1.Nonce != 5 {
		t.Fatalf("tx #1 nonce = %d, want 5", res1.Nonce)
	}

	// Simulate full lock/unlock or process restart: brand-new KeyManager + Signer
	// backed by the same SecretStore and persisted NonceStore while on-chain
	// "latest" nonce is STILL 5 (tx #1 not yet mined).
	kmRestart, err := NewKeyManager(memSecrets)
	if err != nil {
		t.Fatal(err)
	}
	signer2, err := NewSigner(SignerConfig{
		Keys:      kmRestart,
		Nonces:    nonces,
		Reader:    reader,
		Broadcast: bh.client,
		Clock:     func() time.Time { return time.Unix(1_750_000_020, 0) },
	})
	if err != nil {
		t.Fatal(err)
	}
	pl2 := makeSignedRedemptionPayload(t, core.Sepolia, ownerPriv, owner, delegate, recipient, 2_000_000_000_000_000)
	res2, err := signer2.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		RecordID:            "rec-2",
		ApprovalPayloadHash: pl2.Hash(),
		Payload:             pl2,
	})
	if err != nil {
		t.Fatalf("tx #2 after restart SignAndBroadcastRedemption: %v", err)
	}
	if res2.Nonce != 6 {
		t.Fatalf("tx #2 nonce after restart = %d, want 6 (zero nonce collision)", res2.Nonce)
	}
	if res2.TxHash == res1.TxHash {
		t.Fatal("tx #2 collided with tx #1 hash")
	}

	// Verify nonce state persisted both pending txs and NextNonce == 7.
	st, err := nonces.LoadNonceState(ctx, core.Sepolia, delegate)
	if err != nil {
		t.Fatal(err)
	}
	if st.NextNonce != 7 || len(st.Pending) != 2 {
		t.Fatalf("LoadNonceState = NextNonce:%d Pending:%d, want 7 and 2", st.NextNonce, len(st.Pending))
	}

	// Verify strictly "latest" (never "pending") was queried for Helios compatibility.
	for _, tag := range reader.seenNonceTags {
		if tag != "latest" {
			t.Fatalf("eth_getTransactionCount used tag %q, want strictly \"latest\"", tag)
		}
	}

	// Verify on-chain advancement ahead of persisted NextNonce is respected (max(7, 10) = 10).
	reader.mu.Lock()
	reader.nonce = 10
	reader.mu.Unlock()
	if _, err := signer2.SyncConfirmedNonces(ctx, core.Sepolia, owner, ""); err != nil {
		t.Fatalf("SyncConfirmedNonces: %v", err)
	}
	stAfterConfirm, err := nonces.LoadNonceState(ctx, core.Sepolia, delegate)
	if err != nil {
		t.Fatal(err)
	}
	if stAfterConfirm.NextNonce != 10 || len(stAfterConfirm.Pending) != 0 {
		t.Fatalf("after MarkConfirmed: NextNonce=%d Pending=%d, want 10 and 0", stAfterConfirm.NextNonce, len(stAfterConfirm.Pending))
	}
	res3, err := signer2.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		RecordID:            "rec-3",
		ApprovalPayloadHash: pl2.Hash(),
		Payload:             pl2,
	})
	if err != nil {
		t.Fatalf("tx #3 SignAndBroadcastRedemption: %v", err)
	}
	if res3.Nonce != 10 {
		t.Fatalf("tx #3 nonce = %d, want 10", res3.Nonce)
	}

	// Verify all 3 signed transactions are EIP-1559 type 2, signed by delegate,
	// sent to DelegationManager with value 0, and dispatched via PurposeBroadcast!
	sent := bh.txs()
	if len(sent) != 3 {
		t.Fatalf("sent tx count = %d, want 3", len(sent))
	}
	dm := common.Address(registry.FrameworkAddress(registry.DelegationManager))
	for i, tx := range sent {
		if tx.Type() != types.DynamicFeeTxType {
			t.Fatalf("tx[%d] type = %d, want DynamicFeeTxType (2)", i, tx.Type())
		}
		if tx.To() == nil || *tx.To() != dm {
			t.Fatalf("tx[%d] To = %v, want DelegationManager %s", i, tx.To(), dm.Hex())
		}
		if tx.Value().Sign() != 0 {
			t.Fatalf("tx[%d] Value = %s, want 0", i, tx.Value())
		}
		recovered, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
		if err != nil || core.Address(recovered) != delegate {
			t.Fatalf("tx[%d] recovered sender = %s err=%v, want %s", i, recovered.Hex(), err, delegate.Checksum())
		}
	}
	purposes := bh.journal.purposes()
	if len(purposes) != 3 {
		t.Fatalf("egress journal recorded %d broadcasts, want 3", len(purposes))
	}
	for i, p := range purposes {
		if p != egress.PurposeBroadcast {
			t.Fatalf("broadcast[%d] egress purpose = %q, want %q", i, p, egress.PurposeBroadcast)
		}
	}
}

func TestSignerRefusesNonDelegationManagerAndForeignDelegate(t *testing.T) {
	ctx := context.Background()
	memSecrets := secrets.NewMemoryStore()
	km, _ := NewKeyManager(memSecrets)
	nonces := NewMemNonceStore()
	ownerPriv, owner := makeTestOwnerKey(t)
	_, foreignDelegate := makeTestOwnerKey(t)
	_, recipient := makeTestOwnerKey(t)

	delegate, err := km.Create(ctx, core.Sepolia, owner)
	if err != nil {
		t.Fatal(err)
	}

	reader := &fakeReadCaller{
		nonce:          0,
		balanceWei:     new(big.Int).Mul(big.NewInt(5), big.NewInt(1e18)),
		baseFeeWei:     big.NewInt(10_000_000_000),
		priorityFeeWei: big.NewInt(1_000_000_000),
		gasEstimate:    100_000,
	}
	bh := newBroadcastHarness(t)
	signer, err := NewSigner(SignerConfig{
		Keys:      km,
		Nonces:    nonces,
		Reader:    reader,
		Broadcast: bh.client,
	})
	if err != nil {
		t.Fatal(err)
	}

	validRedeem := makeSignedRedemptionPayload(t, core.Sepolia, ownerPriv, owner, delegate, recipient, 1_000_000)

	// 1. Native ETH transfer directly to EOA (outside DelegationManager).
	directETH, _ := build.ETH(core.Sepolia, delegate, recipient, core.UnitsFromUint64(1_000_000))
	if _, err := signer.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		ApprovalPayloadHash: directETH.Hash(),
		Payload:             directETH,
	}); !errors.Is(err, ErrRefused) {
		t.Fatalf("direct ETH transfer err = %v, want ErrRefused", err)
	}

	// 2. Non-zero Value to DelegationManager.
	nonZeroVal := validRedeem
	nonZeroVal.Value = core.UnitsFromUint64(1)
	if _, err := signer.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		ApprovalPayloadHash: nonZeroVal.Hash(),
		Payload:             nonZeroVal,
	}); !errors.Is(err, ErrRefused) {
		t.Fatalf("non-zero value to DelegationManager err = %v, want ErrRefused", err)
	}

	// 3. Foreign delegate inside redeemDelegations calldata (payload.From spoofed to delegate).
	foreignPl := makeSignedRedemptionPayload(t, core.Sepolia, ownerPriv, owner, foreignDelegate, recipient, 1_000_000)
	foreignPl.From = delegate
	if _, err := signer.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		ApprovalPayloadHash: foreignPl.Hash(),
		Payload:             foreignPl,
	}); !errors.Is(err, ErrRefused) {
		t.Fatalf("foreign delegate calldata err = %v, want ErrRefused", err)
	}

	// 4. Arbitrary calldata sent to DelegationManager.
	arbitraryData := validRedeem
	arbitraryData.Data = []byte{0xde, 0xad, 0xbe, 0xef}
	if _, err := signer.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		ApprovalPayloadHash: arbitraryData.Hash(),
		Payload:             arbitraryData,
	}); !errors.Is(err, ErrRefused) {
		t.Fatalf("arbitrary calldata err = %v, want ErrRefused", err)
	}

	// 5. Approval payload hash mismatch.
	if _, err := signer.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		ApprovalPayloadHash: [32]byte{0xaa},
		Payload:             validRedeem,
	}); !errors.Is(err, ErrRefused) {
		t.Fatalf("approval hash mismatch err = %v, want ErrRefused", err)
	}

	// 6. FeeCap exceeded (RNS-22).
	if _, err := signer.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		ApprovalPayloadHash: validRedeem.Hash(),
		Payload:             validRedeem,
		FeeCapWei:           big.NewInt(1),
	}); !errors.Is(err, ErrFeeCapExceeded) {
		t.Fatalf("fee cap exceeded err = %v, want ErrFeeCapExceeded", err)
	}

	// 7. Insufficient ETH gas funds.
	reader.balanceWei = big.NewInt(1)
	if _, err := signer.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
		Owner:               owner,
		ApprovalPayloadHash: validRedeem.Hash(),
		Payload:             validRedeem,
	}); !errors.Is(err, ErrGasFunds) {
		t.Fatalf("insufficient gas funds err = %v, want ErrGasFunds", err)
	}

	// Zero transactions must have been broadcast across all 7 refused attempts!
	if got := len(bh.txs()); got != 0 {
		t.Fatalf("refused attempts broadcast %d txs, want 0", got)
	}
	if got := len(bh.journal.purposes()); got != 0 {
		t.Fatalf("refused attempts touched broadcast egress %d times, want 0", got)
	}
}

func TestSignerConcurrentBroadcastZeroNonceCollision(t *testing.T) {
	ctx := context.Background()
	memSecrets := secrets.NewMemoryStore()
	km, _ := NewKeyManager(memSecrets)
	nonces := NewMemNonceStore()
	ownerPriv, owner := makeTestOwnerKey(t)
	_, recipient := makeTestOwnerKey(t)
	delegate, err := km.Create(ctx, core.Anvil, owner)
	if err != nil {
		t.Fatal(err)
	}

	reader := &fakeReadCaller{
		nonce:          0,
		balanceWei:     new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)),
		baseFeeWei:     big.NewInt(1_000_000_000),
		priorityFeeWei: big.NewInt(100_000_000),
		gasEstimate:    90_000,
	}
	bh := newBroadcastHarness(t)
	signer, err := NewSigner(SignerConfig{
		Keys:      km,
		Nonces:    nonces,
		Reader:    reader,
		Broadcast: bh.client,
	})
	if err != nil {
		t.Fatal(err)
	}

	const n = 8
	pl := makeSignedRedemptionPayload(t, core.Anvil, ownerPriv, owner, delegate, recipient, 500_000)

	var wg sync.WaitGroup
	gotNonces := make([]uint64, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := signer.SignAndBroadcastRedemption(ctx, RedemptionTxRequest{
				Owner:               owner,
				ApprovalPayloadHash: pl.Hash(),
				Payload:             pl,
			})
			errs[idx] = err
			gotNonces[idx] = res.Nonce
		}(i)
	}
	wg.Wait()

	seen := make(map[uint64]bool, n)
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		if seen[gotNonces[i]] {
			t.Fatalf("duplicate nonce %d allocated concurrently", gotNonces[i])
		}
		seen[gotNonces[i]] = true
	}
}

func TestSignerPersistsSignedTransactionBeforeAcknowledgment(t *testing.T) {
	ctx := context.Background()
	km, _ := NewKeyManager(secrets.NewMemoryStore())
	nonces := NewMemNonceStore()
	ownerKey, owner := makeTestOwnerKey(t)
	_, recipient := makeTestOwnerKey(t)
	delegate, err := km.Create(ctx, core.Anvil, owner)
	if err != nil {
		t.Fatal(err)
	}
	harness := newBroadcastHarness(t)
	harness.lieOnHash = true
	cfg := SignerConfig{
		Keys: km, Nonces: nonces, Broadcast: harness.client,
		Reader: &fakeReadCaller{balanceWei: big.NewInt(1_000_000_000)},
	}
	signer, err := NewSigner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	payload := makeSignedRedemptionPayload(t, core.Anvil, ownerKey, owner, delegate, recipient, 500_000)
	req := RedemptionTxRequest{
		Owner: owner, Payload: payload, ApprovalPayloadHash: payload.Hash(),
		GasLimit: 100_000, MaxFee: core.UnitsFromUint64(10),
	}
	if _, err := signer.SignAndBroadcastRedemption(ctx, req); !errors.Is(err, ErrBroadcastMismatch) {
		t.Fatalf("broadcast error = %v", err)
	}
	state, err := nonces.LoadNonceState(ctx, core.Anvil, delegate)
	if err != nil {
		t.Fatal(err)
	}
	if state.NextNonce != 1 || len(state.Pending) != 1 {
		t.Fatalf("lost acknowledgment left no recoverable transaction: next=%d pending=%d", state.NextNonce, len(state.Pending))
	}
	if state.Pending[0].Acknowledged || state.Pending[0].TxHash != [32]byte(harness.txs()[0].Hash()) || len(state.Pending[0].RawTx) == 0 {
		t.Fatal("persisted transaction differs from dispatched transaction")
	}
	if _, err := signer.SignAndBroadcastRedemption(ctx, req); !errors.Is(err, ErrUnresolvedBroadcast) {
		t.Fatalf("second payment before recovery: %v", err)
	}
	harness.mu.Lock()
	harness.lieOnHash = false
	harness.mu.Unlock()
	reopened, err := NewSigner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.RetryPending(ctx, core.Anvil, owner, "", state.Pending[0].TxHash); err != nil {
		t.Fatal(err)
	}
	sent := harness.txs()
	if len(sent) != 2 || sent[0].Hash() != sent[1].Hash() {
		t.Fatal("recovery did not reuse the original signed transaction")
	}

}
