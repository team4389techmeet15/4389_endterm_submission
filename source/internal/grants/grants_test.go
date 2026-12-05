package grants

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/secrets"
	"accesslayer/internal/session"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

type noopJournal struct{}

func (noopJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (noopJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

type fakeGrantRPC struct {
	mu             sync.Mutex
	chainID        core.ChainID
	blockNum       uint64
	blockTime      uint64
	baseFeeWei     *big.Int
	priorityFeeWei *big.Int
	codeByAddr     map[core.Address][]byte
	ethByAddr      map[core.Address]*big.Int
	tokBal         map[core.Address]map[core.Address]*big.Int // token -> owner -> bal
	tokDecimals    map[core.Address]uint8
	nonceByAddr    map[core.Address]uint64
	ownerNonceEnf  map[core.Address]*big.Int
	disabledByHash map[[32]byte]bool
	availByHash    map[[32]byte]*big.Int
	gasEstimate    uint64
}

func newFakeGrantRPC(t *testing.T, chainID core.ChainID, blockTime uint64) *fakeGrantRPC {
	t.Helper()
	f, err := os.Open("../../testdata/grantframework/runtime-sepolia.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var frameworkCode map[core.Address]hexutil.Bytes
	if err := json.NewDecoder(z).Decode(&frameworkCode); err != nil {
		t.Fatal(err)
	}
	codeByAddr := make(map[core.Address][]byte, len(frameworkCode))
	for addr, code := range frameworkCode {
		codeByAddr[addr] = code
	}
	return &fakeGrantRPC{
		chainID:        chainID,
		blockNum:       100,
		blockTime:      blockTime,
		baseFeeWei:     big.NewInt(10_000_000_000),
		priorityFeeWei: big.NewInt(1_000_000_000),
		codeByAddr:     codeByAddr,
		ethByAddr:      make(map[core.Address]*big.Int),
		tokBal:         make(map[core.Address]map[core.Address]*big.Int),
		tokDecimals:    make(map[core.Address]uint8),
		nonceByAddr:    make(map[core.Address]uint64),
		ownerNonceEnf:  make(map[core.Address]*big.Int),
		disabledByHash: make(map[[32]byte]bool),
		availByHash:    make(map[[32]byte]*big.Int),
		gasEstimate:    140_000,
	}
}

func (f *fakeGrantRPC) header() *types.Header {
	return &types.Header{
		ParentHash:  common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222"),
		UncleHash:   types.EmptyUncleHash,
		Root:        types.EmptyRootHash,
		TxHash:      types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(0),
		Number:      new(big.Int).SetUint64(f.blockNum),
		GasLimit:    30_000_000,
		Time:        f.blockTime,
		BaseFee:     new(big.Int).Set(f.baseFeeWei),
	}
}

func (f *fakeGrantRPC) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch method {
	case "eth_chainId":
		return json.Marshal(f.chainID.Hex())
	case "eth_getBlockByNumber":
		hdr := f.header()
		raw, err := json.Marshal(hdr)
		if err != nil {
			return nil, err
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["hash"] = hdr.Hash().Hex()
		return json.Marshal(m)
	case "eth_getCode":
		addr, _ := core.ParseAddress(args[0].(string))
		if registry.IsFrameworkContract(addr) {
			pin, ok := args[1].(read.BlockHashParam)
			if !ok || !pin.RequireCanonical || pin.BlockHash != f.header().Hash().Hex() {
				return nil, errors.New("framework bytecode read was not pinned to the canonical block")
			}
		}
		return json.Marshal("0x" + hex.EncodeToString(f.codeByAddr[addr]))
	case "eth_getBalance":
		addr, _ := core.ParseAddress(args[0].(string))
		bal := f.ethByAddr[addr]
		if bal == nil {
			bal = big.NewInt(0)
		}
		return json.Marshal(hexutil.EncodeBig(bal))
	case "eth_getTransactionCount":
		addr, _ := core.ParseAddress(args[0].(string))
		return json.Marshal(hexutil.EncodeUint64(f.nonceByAddr[addr]))
	case "eth_maxPriorityFeePerGas":
		return json.Marshal(hexutil.EncodeBig(f.priorityFeeWei))
	case "eth_estimateGas":
		return json.Marshal(hexutil.EncodeUint64(f.gasEstimate))
	case "eth_call":
		callObj := args[0].(map[string]any)
		to, _ := core.ParseAddress(callObj["to"].(string))
		dataHex := strings.TrimPrefix(callObj["data"].(string), "0x")
		data, _ := hex.DecodeString(dataHex)
		return f.handleEthCall(to, data)
	default:
		return nil, errors.New("unexpected RPC method: " + method)
	}
}

func (f *fakeGrantRPC) handleEthCall(to core.Address, data []byte) (json.RawMessage, error) {
	if len(data) < 4 {
		return nil, errors.New("short eth_call")
	}
	sel := data[:4]
	dm := registry.FrameworkAddress(registry.DelegationManager)
	nonceEnf := registry.FrameworkAddress(registry.NonceEnforcer)
	natPerEnf := registry.FrameworkAddress(registry.NativeTokenPeriodTransferEnforcer)
	ercPerEnf := registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer)

	switch {
	case to == dm && bytes.Equal(sel, selDisabledDelegations) && len(data) == 36:
		var h [32]byte
		copy(h[:], data[4:36])
		word := make([]byte, 32)
		if f.disabledByHash[h] {
			word[31] = 1
		}
		return json.Marshal("0x" + hex.EncodeToString(word))
	case to == nonceEnf && bytes.Equal(sel, selCurrentNonce) && len(data) == 68:
		var owner core.Address
		copy(owner[:], data[48:68])
		v := f.ownerNonceEnf[owner]
		if v == nil {
			v = big.NewInt(0)
		}
		word := make([]byte, 32)
		v.FillBytes(word)
		return json.Marshal("0x" + hex.EncodeToString(word))
	case (to == natPerEnf || to == ercPerEnf) && bytes.Equal(sel, selGetAvailableAmount) && len(data) >= 36:
		var h [32]byte
		copy(h[:], data[4:36])
		v := f.availByHash[h]
		if v == nil {
			v = big.NewInt(0)
		}
		word := make([]byte, 32)
		v.FillBytes(word)
		return json.Marshal("0x" + hex.EncodeToString(word))
	case bytes.Equal(sel, []byte{0x31, 0x3c, 0xe5, 0x67}): // decimals()
		dec := f.tokDecimals[to]
		word := make([]byte, 32)
		word[31] = dec
		return json.Marshal("0x" + hex.EncodeToString(word))
	case bytes.Equal(sel, []byte{0x70, 0xa0, 0x82, 0x31}) && len(data) == 36: // balanceOf(address)
		var owner core.Address
		copy(owner[:], data[16:36])
		var v *big.Int
		if m := f.tokBal[to]; m != nil {
			v = m[owner]
		}
		if v == nil {
			v = big.NewInt(0)
		}
		word := make([]byte, 32)
		v.FillBytes(word)
		return json.Marshal("0x" + hex.EncodeToString(word))
	default:
		return nil, errors.New("unhandled eth_call")
	}
}

type fakeSimulator struct {
	mu               sync.Mutex
	refuseBatch      bool
	refuseRecipient  core.Address
	seenSingleFund   []core.Address
	seenBatchFund    []core.Address
	seenBatchLengths []int
}

func (s *fakeSimulator) Simulate(context.Context, sim.Request) (sim.Result, error) {
	return sim.Result{}, errors.New("unexpected direct Simulate")
}

func (s *fakeSimulator) SimulateBatch(context.Context, sim.BatchRequest) (sim.Result, error) {
	return sim.Result{}, errors.New("unexpected direct SimulateBatch")
}

func (s *fakeSimulator) SimulateRedemption(_ context.Context, req sim.RedemptionRequest) (sim.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(req.Payments) == 1 {
		s.seenSingleFund = append(s.seenSingleFund, req.Funder)
	}
	for _, p := range req.Payments {
		if !s.refuseRecipient.IsZero() && p.To == s.refuseRecipient {
			return sim.Result{}, sim.ErrReverted
		}
	}
	return sim.Result{
		Mode:        sim.ModeAnvilFork,
		BlockNumber: req.Prepared.Head.Number,
		BlockHash:   req.Prepared.Head.Hash,
		Fees: sim.FeeQuote{
			BaseFee:        big.NewInt(10_000_000_000),
			PriorityFee:    big.NewInt(1_000_000_000),
			MaxFee:         big.NewInt(21_000_000_000),
			GasEstimate:    120_000,
			GasLimit:       144_000,
			GasUsed:        110_000,
			MaxTotalFeeWei: new(big.Int).Mul(big.NewInt(144_000), big.NewInt(21_000_000_000)),
		},
	}, nil
}

func (s *fakeSimulator) SimulateRedemptionBatch(ctx context.Context, req sim.RedemptionRequest) (sim.Result, error) {
	s.mu.Lock()
	s.seenBatchFund = append(s.seenBatchFund, req.Funder)
	s.seenBatchLengths = append(s.seenBatchLengths, len(req.Payments))
	refuse := s.refuseBatch
	s.mu.Unlock()
	if refuse {
		return sim.Result{}, sim.ErrReverted
	}
	return s.SimulateRedemption(ctx, req)
}

func makeKey(t *testing.T) (*ecdsa.PrivateKey, core.Address) {
	t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return priv, core.Address(crypto.PubkeyToAddress(priv.PublicKey))
}

func eip7702Designator(target core.Address) []byte {
	out := make([]byte, 23)
	out[0], out[1], out[2] = 0xef, 0x01, 0x00
	copy(out[3:23], target[:])
	return out
}

func signReturnedGrantJSON(t *testing.T, chainID core.ChainID, ownerPriv *ecdsa.PrivateKey, g build.Grant, asArray bool) (json.RawMessage, build.Delegation) {
	t.Helper()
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

	ctxBytes, err := build.PermissionContext(del)
	if err != nil {
		t.Fatalf("build.PermissionContext: %v", err)
	}
	entry := map[string]any{
		"context": "0x" + hex.EncodeToString(ctxBytes),
		"signerMeta": map[string]any{
			"delegationManager": registry.FrameworkAddress(registry.DelegationManager).Checksum(),
		},
	}
	var raw []byte
	if asArray {
		raw, err = json.Marshal([]any{entry})
	} else {
		raw, err = json.Marshal(entry)
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw, del
}

func newBroadcastServer(t *testing.T) (*rpc.BroadcastClient, *[]*types.Transaction, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var sent []*types.Transaction
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64   `json:"id"`
			Params []string `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		raw, _ := hex.DecodeString(strings.TrimPrefix(req.Params[0], "0x"))
		tx := new(types.Transaction)
		_ = tx.UnmarshalBinary(raw)
		mu.Lock()
		sent = append(sent, tx)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  tx.Hash().Hex(),
		})
	}))
	ep, err := egress.NewRPCEndpointWithPurpose(egress.RPCEndpointConfig{
		RawURL:  srv.URL,
		Journal: noopJournal{},
	}, egress.PurposeBroadcast)
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	bc, err := rpc.NewBroadcast(ep)
	if err != nil {
		ep.Close()
		srv.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ep.Close()
		srv.Close()
	})
	return bc, &sent, &mu
}

func TestBuildPermissionRequestERC7715(t *testing.T) {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	usdc, ok := reg.BySymbol("USDC")
	if !ok {
		t.Fatal("Sepolia registry missing USDC")
	}
	_, owner := makeKey(t)
	_, sess := makeKey(t)
	_, r1 := makeKey(t)
	_, r2 := makeKey(t)

	// 1. ETH allowance with 2 recipients + PerPayment.
	ethAllow := build.Grant{
		Owner:      owner,
		Session:    sess,
		Recipients: []core.Address{r1, r2},
		Total:      core.UnitsFromUint64(5_000_000_000_000_000),
		PerPayment: core.UnitsFromUint64(1_000_000_000_000_000),
		Start:      1_750_000_000,
		Expiry:     1_760_000_000,
	}
	pr, err := BuildPermissionRequest(core.Sepolia, reg, ethAllow)
	if err != nil {
		t.Fatalf("BuildPermissionRequest(ETH allowance): %v", err)
	}
	if pr.Kind != KindAllowance || pr.PermissionType != "native-token-allowance" || pr.BridgeRequest == nil {
		t.Fatalf("unexpected allowance result: kind=%s type=%s", pr.Kind, pr.PermissionType)
	}
	if len(pr.Enforcers) != 5 {
		t.Fatalf("expected 5 native enforcers, got %d", len(pr.Enforcers))
	}
	var parsed map[string]any
	if err := json.Unmarshal(pr.RawJSON, &parsed); err != nil {
		t.Fatalf("unmarshal RawJSON: %v", err)
	}
	if parsed["chainId"] != core.Sepolia.Hex() || parsed["from"] != owner.Checksum() || parsed["to"] != sess.Checksum() {
		t.Fatalf("unexpected wire header: %+v", parsed)
	}

	// 2. ERC-20 periodic grant produces both RawJSON and typed walletbridge.RequestGrantRequest.
	ercPeriodic := build.Grant{
		Owner:         owner,
		Session:       sess,
		Token:         usdc.Address,
		Recipients:    []core.Address{r1},
		PeriodAmount:  core.UnitsFromUint64(25_000_000),
		PeriodSeconds: 86_400,
		Start:         1_750_000_000,
		Expiry:        1_760_000_000,
	}
	pr2, err := BuildPermissionRequest(core.Sepolia, reg, ercPeriodic)
	if err != nil {
		t.Fatalf("BuildPermissionRequest(ERC20 periodic): %v", err)
	}
	if pr2.Kind != KindPeriodic || pr2.PermissionType != "erc20-token-periodic" || pr2.BridgeRequest == nil {
		t.Fatalf("unexpected periodic result: %+v", pr2)
	}
	if pr2.BridgeRequest.Token != usdc.Address.Checksum() || pr2.BridgeRequest.PeriodSeconds != 86_400 {
		t.Fatalf("unexpected bridge request: %+v", pr2.BridgeRequest)
	}

	// 3. Refusals: Mainnet, framework contract recipient, >1 ERC-20 recipient.
	if _, err := BuildPermissionRequest(core.Mainnet, reg, ethAllow); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("Mainnet err = %v, want ErrInvalidGrant", err)
	}
	badRecip := ethAllow
	badRecip.Recipients = []core.Address{registry.FrameworkAddress(registry.DelegationManager)}
	if _, err := BuildPermissionRequest(core.Sepolia, reg, badRecip); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("framework recipient err = %v, want ErrInvalidGrant", err)
	}
	badERC20 := ercPeriodic
	badERC20.Recipients = []core.Address{r1, r2}
	if _, err := BuildPermissionRequest(core.Sepolia, reg, badERC20); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("multi-recipient ERC-20 err = %v, want ErrInvalidGrant", err)
	}
}

func TestVerifyReturnedGrantSuccessAndTamperRejections(t *testing.T) {
	ctx := context.Background()
	reg, _ := registry.Load(core.Sepolia)
	ownerPriv, owner := makeKey(t)
	otherPriv, _ := makeKey(t)
	_, sess := makeKey(t)
	_, foreignSess := makeKey(t)
	_, r1 := makeKey(t)

	rpcMock := newFakeGrantRPC(t, core.Sepolia, 1_750_000_100)
	rpcMock.codeByAddr[owner] = eip7702Designator(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
	reader, err := read.NewReader(rpcMock, core.Sepolia, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}

	nonce := core.UnitsFromUint64(0)
	salt := core.UnitsFromUint64(99)
	requested := build.Grant{
		Owner:      owner,
		Session:    sess,
		Recipients: []core.Address{r1},
		Total:      core.UnitsFromUint64(10_000_000_000_000_000),
		PerPayment: core.UnitsFromUint64(2_000_000_000_000_000),
		Start:      1_750_000_000,
		Expiry:     1_760_000_000,
	}
	signedGrant := requested
	signedGrant.Nonce = &nonce
	signedGrant.Salt = &salt

	// Valid returned grant (array format) passes all verification checks.
	rawValid, valid := signReturnedGrantJSON(t, core.Sepolia, ownerPriv, signedGrant, true)
	vg, err := VerifyReturnedGrant(ctx, reader, reg, "grant-1", requested, rawValid)
	if err != nil {
		t.Fatalf("VerifyReturnedGrant valid: %v", err)
	}
	if !vg.OwnerSmartAccount || vg.DelegationHash == ([32]byte{}) || vg.Grant.Nonce == nil || vg.Grant.Salt == nil {
		t.Fatalf("unexpected verified grant: %+v", vg)
	}
	noncanonical := valid
	noncanonical.Signature = bytes.Clone(valid.Signature)
	s := new(big.Int).SetBytes(valid.Signature[32:64])
	s.Sub(crypto.S256().Params().N, s).FillBytes(noncanonical.Signature[32:64])
	noncanonical.Signature[64] = 55 - valid.Signature[64]
	pc, err := build.PermissionContext(noncanonical)
	if err != nil {
		t.Fatal(err)
	}
	rawNoncanonical, err := json.Marshal(map[string]string{
		"context":           hexutil.Encode(pc),
		"delegationManager": registry.FrameworkAddress(registry.DelegationManager).Checksum(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyReturnedGrant(ctx, reader, reg, "grant-high-s", requested, rawNoncanonical); !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("noncanonical signature err = %v, want ErrVerificationFailed", err)
	}

	// 1. Wrong delegate inside delegation.
	wrongDelGrant := signedGrant
	wrongDelGrant.Session = foreignSess
	rawWrongDel, _ := signReturnedGrantJSON(t, core.Sepolia, ownerPriv, wrongDelGrant, true)
	if _, err := VerifyReturnedGrant(ctx, reader, reg, "grant-bad-del", requested, rawWrongDel); !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("wrong delegate err = %v, want ErrVerificationFailed", err)
	}

	// 2. Wrong signature (signed by attacker instead of owner).
	rawForgedSig, _ := signReturnedGrantJSON(t, core.Sepolia, otherPriv, signedGrant, false)
	if _, err := VerifyReturnedGrant(ctx, reader, reg, "grant-bad-sig", requested, rawForgedSig); !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("forged signature err = %v, want ErrVerificationFailed", err)
	}

	// 3. Tampered caveat enforcer (unregistered enforcer address).
	del, _ := signedGrant.Delegation()
	_, rogueEnforcer := makeKey(t)
	del.Caveats[1].Enforcer = rogueEnforcer
	dHash := del.SigningHash(core.Sepolia)
	sig, _ := crypto.Sign(dHash[:], ownerPriv)
	sig[64] += 27
	del.Signature = sig
	ctxBytes, _ := build.PermissionContext(del)
	rawRogueEnf, _ := json.Marshal(map[string]any{
		"context":           "0x" + hex.EncodeToString(ctxBytes),
		"delegationManager": registry.FrameworkAddress(registry.DelegationManager).Checksum(),
	})
	if _, err := VerifyReturnedGrant(ctx, reader, reg, "grant-rogue-enf", requested, rawRogueEnf); !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("rogue enforcer err = %v, want ErrVerificationFailed", err)
	}

	// 4. Tampered expiry (extended past requested).
	tamperedExpiry := signedGrant
	tamperedExpiry.Expiry = requested.Expiry + 86_400
	rawTamperedExp, _ := signReturnedGrantJSON(t, core.Sepolia, ownerPriv, tamperedExpiry, true)
	if _, err := VerifyReturnedGrant(ctx, reader, reg, "grant-bad-exp", requested, rawTamperedExp); !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("tampered expiry err = %v, want ErrVerificationFailed", err)
	}

	// 5. Wrong delegationManager address in MetaMask envelope.
	rawWrongDM, _ := json.Marshal(map[string]any{
		"context":           "0x" + hex.EncodeToString(ctxBytes),
		"delegationManager": r1.Checksum(),
	})
	if _, err := VerifyReturnedGrant(ctx, reader, reg, "grant-bad-dm", requested, rawWrongDM); !errors.Is(err, ErrVerificationFailed) {
		t.Fatalf("wrong delegationManager err = %v, want ErrVerificationFailed", err)
	}

	// 6. Owner NOT delegated to EIP7702StatelessDeleGator -> ErrOwnerNotDelegated.
	rpcMock.codeByAddr[owner] = nil
	if _, err := VerifyReturnedGrant(ctx, reader, reg, "grant-no-7702", requested, rawValid); !errors.Is(err, ErrOwnerNotDelegated) {
		t.Fatalf("undelegated owner err = %v, want ErrOwnerNotDelegated", err)
	}
}

func TestExecuteSingleAndPayDueBatchAndFallback(t *testing.T) {
	ctx := context.Background()
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	nowUnix := uint64(1_750_000_500)
	nowFn := func() time.Time { return time.Unix(int64(nowUnix), 0).UTC() }

	ownerPriv, owner := makeKey(t)
	_, r1 := makeKey(t)
	_, r2 := makeKey(t)
	_, r3 := makeKey(t)

	memSecrets := secrets.NewMemoryStore()
	km, err := session.NewKeyManager(memSecrets)
	if err != nil {
		t.Fatal(err)
	}
	sessAddr, err := km.Create(ctx, core.Sepolia, owner)
	if err != nil {
		t.Fatal(err)
	}
	nonces := session.NewMemNonceStore()

	rpcMock := newFakeGrantRPC(t, core.Sepolia, nowUnix)
	rpcMock.codeByAddr[owner] = eip7702Designator(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
	rpcMock.ethByAddr[owner] = new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18))
	rpcMock.ethByAddr[sessAddr] = new(big.Int).Mul(big.NewInt(2), big.NewInt(1e18))
	rpcMock.ownerNonceEnf[owner] = big.NewInt(0)

	reader, err := read.NewReader(rpcMock, core.Sepolia, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bc, sentPtr, sentMu := newBroadcastServer(t)
	signer, err := session.NewSigner(session.SignerConfig{
		Keys:      km,
		Nonces:    nonces,
		Reader:    rpcMock,
		Broadcast: bc,
		Clock:     nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}
	simMock := &fakeSimulator{}
	exec, err := NewExecutor(ExecutorConfig{
		Reader:    reader,
		Registry:  reg,
		Simulator: simMock,
		Signer:    signer,
		Clock:     nowFn,
	})
	if err != nil {
		t.Fatal(err)
	}

	// --- Part A: Single Allowance Grant (ETH with Go-enforced PerPayment + Total) ---
	nonce0 := core.UnitsFromUint64(0)
	salt1 := core.UnitsFromUint64(1)
	allowGrant := build.Grant{
		Owner:      owner,
		Session:    sessAddr,
		Recipients: []core.Address{r1},
		Total:      core.UnitsFromUint64(3_000_000_000_000_000), // 0.003 ETH total
		PerPayment: core.UnitsFromUint64(2_000_000_000_000_000), // 0.002 ETH per payment (Go-enforced)
		Start:      nowUnix - 100,
		Expiry:     nowUnix + 10_000,
		Nonce:      &nonce0,
		Salt:       &salt1,
	}
	rawAllow, _ := signReturnedGrantJSON(t, core.Sepolia, ownerPriv, allowGrant, true)
	vgAllow, err := VerifyReturnedGrant(ctx, reader, reg, "g-allow", allowGrant, rawAllow)
	if err != nil {
		t.Fatalf("VerifyReturnedGrant(allow): %v", err)
	}
	rpcMock.availByHash[vgAllow.DelegationHash] = allowGrant.Total.BigInt()

	pay1 := chain.Payment{
		ChainID:  core.Sepolia,
		From:     owner,
		To:       r1,
		Asset:    "ETH",
		Amount:   core.UnitsFromUint64(2_000_000_000_000_000),
		Decimals: 18,
	}

	// 1. Refusal when IntentExactTier == false (non-Exact tier).
	if _, err := exec.ExecuteSingle(ctx, SingleRequest{
		RecordID:         "rec-nonexact",
		Revision:         1,
		Grant:            vgAllow,
		Payment:          pay1,
		IntentMatched:    true,
		IntentExactTier:  false,
		RiskConfirmed:    true,
		RiskHash:         [32]byte{1},
		ContactUnchanged: true,
	}); !errors.Is(err, ErrIntentNotExact) {
		t.Fatalf("non-Exact tier err = %v, want ErrIntentNotExact", err)
	}

	// 2. Refusal when Go-enforced PerPayment cap is exceeded.
	payOverPer := pay1
	payOverPer.Amount = core.UnitsFromUint64(2_500_000_000_000_000)
	if _, err := exec.ExecuteSingle(ctx, SingleRequest{
		RecordID:         "rec-overper",
		Revision:         1,
		Grant:            vgAllow,
		Payment:          payOverPer,
		IntentMatched:    true,
		IntentExactTier:  true,
		RiskConfirmed:    true,
		RiskHash:         [32]byte{1},
		ContactUnchanged: true,
	}); !errors.Is(err, ErrPerPaymentExceeded) {
		t.Fatalf("over PerPayment err = %v, want ErrPerPaymentExceeded", err)
	}

	// 3. Refusal when grant is expired.
	expiringGrant := allowGrant
	expiringGrant.Expiry = nowUnix + 100
	rawExpiring, _ := signReturnedGrantJSON(t, core.Sepolia, ownerPriv, expiringGrant, true)
	expiredVG, err := VerifyReturnedGrant(ctx, reader, reg, "g-expiring", expiringGrant, rawExpiring)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.ExecuteSingle(ctx, SingleRequest{
		RecordID:         "rec-expired",
		Revision:         1,
		Grant:            expiredVG,
		Payment:          pay1,
		IntentMatched:    true,
		IntentExactTier:  true,
		RiskConfirmed:    true,
		RiskHash:         [32]byte{1},
		ContactUnchanged: true,
	}); !errors.Is(err, ErrGrantExpired) {
		t.Fatalf("expired grant err = %v, want ErrGrantExpired", err)
	}

	// 4. Valid single redemption executes end-to-end!
	singleRes, err := exec.ExecuteSingle(ctx, SingleRequest{
		RecordID:         "rec-ok-1",
		Revision:         1,
		Grant:            vgAllow,
		Payment:          pay1,
		IntentMatched:    true,
		IntentExactTier:  true,
		RiskConfirmed:    true,
		RiskHash:         [32]byte{1},
		ContactUnchanged: true,
	})
	if err != nil {
		t.Fatalf("ExecuteSingle valid: %v", err)
	}
	if singleRes.Broadcast.TxHash == ([32]byte{}) || singleRes.Broadcast.Nonce != 0 {
		t.Fatalf("unexpected single broadcast: %+v", singleRes.Broadcast)
	}
	if len(simMock.seenSingleFund) != 1 || simMock.seenSingleFund[0] != owner {
		t.Fatalf("expected sim Funder == owner, got %v", simMock.seenSingleFund)
	}

	// 5. Second payment of 0.002 ETH exceeds Go-tracked remaining Total (0.001 ETH left) -> refused!
	if _, err := exec.ExecuteSingle(ctx, SingleRequest{
		RecordID:         "rec-overtotal",
		Revision:         1,
		Grant:            vgAllow,
		Payment:          pay1,
		IntentMatched:    true,
		IntentExactTier:  true,
		RiskConfirmed:    true,
		RiskHash:         [32]byte{1},
		ContactUnchanged: true,
	}); !errors.Is(err, ErrAllowanceExceeded) {
		t.Fatalf("over remaining Total err = %v, want ErrAllowanceExceeded", err)
	}

	// --- Part B: Periodic Grant Batching (DT-39) ---
	makePeriodic := func(id string, recipient core.Address, saltVal uint64) VerifiedGrant {
		s := core.UnitsFromUint64(saltVal)
		g := build.Grant{
			Owner:         owner,
			Session:       sessAddr,
			Recipients:    []core.Address{recipient},
			PeriodAmount:  core.UnitsFromUint64(1_000_000_000_000_000),
			PeriodSeconds: 86_400,
			Start:         nowUnix - 50,
			Expiry:        nowUnix + 500_000,
			Nonce:         &nonce0,
			Salt:          &s,
		}
		raw, _ := signReturnedGrantJSON(t, core.Sepolia, ownerPriv, g, true)
		vg, err := VerifyReturnedGrant(ctx, reader, reg, id, g, raw)
		if err != nil {
			t.Fatalf("VerifyReturnedGrant(%s): %v", id, err)
		}
		rpcMock.availByHash[vg.DelegationHash] = g.PeriodAmount.BigInt()
		return vg
	}

	pg1 := makePeriodic("pg-1", r1, 101)
	pg2 := makePeriodic("pg-2", r2, 102)
	pg3 := makePeriodic("pg-3", r3, 103)

	schedule := PayDueRequest{
		Owner:  owner,
		Grants: []VerifiedGrant{pg1, pg2, pg3},
		RiskApprovals: map[[32]byte][32]byte{
			pg1.DelegationHash: {1},
			pg2.DelegationHash: {2},
			pg3.DelegationHash: {3},
		},
	}
	unapproved := schedule
	unapproved.RiskApprovals = nil
	skipped, err := exec.PayDue(ctx, unapproved)
	if err != nil || len(skipped.Paid) != 0 || len(skipped.SkippedGrantIDs) != 3 {
		t.Fatalf("unapproved schedules executed: %+v, %v", skipped, err)
	}
	// A pass that yields stops after the on-chain checks with nothing sent.
	sentMu.Lock()
	sentBefore := len(*sentPtr)
	sentMu.Unlock()
	yielding := schedule
	yielding.Yield = func() bool { return true }
	if res, err := exec.PayDue(ctx, yielding); !errors.Is(err, ErrYielded) || len(res.Paid) != 0 {
		t.Fatalf("yielding pass: %+v, %v", res, err)
	}
	sentMu.Lock()
	sentAfter := len(*sentPtr)
	sentMu.Unlock()
	if sentAfter != sentBefore {
		t.Fatal("a yielding pass sent a transaction")
	}
	dueRes, err := exec.PayDue(ctx, schedule)
	if err != nil {
		t.Fatalf("PayDue batch: %v", err)
	}
	if dueRes.BatchTxCount != 1 || dueRes.SingleTxCount != 0 || dueRes.BatchFallbackUsed {
		t.Fatalf("unexpected PayDue batch counts: %+v", dueRes)
	}
	if len(dueRes.Paid) != 3 {
		t.Fatalf("expected 3 paid periodic grants, got %d", len(dueRes.Paid))
	}
	batchHash := dueRes.Paid[0].TxHash
	for i, p := range dueRes.Paid {
		if !p.Batched || p.TxHash != batchHash || p.Err != nil || p.BatchIndex != i {
			t.Fatalf("paid[%d] = %+v, want batched with shared hash", i, p)
		}
	}
	// Inspect the actual broadcast transaction: must decode via decode.RedeemAll to 3 redemptions!
	sentMu.Lock()
	lastTx := (*sentPtr)[len(*sentPtr)-1]
	sentMu.Unlock()
	reds, err := decode.RedeemAll(lastTx.Data())
	if err != nil || len(reds) != 3 {
		t.Fatalf("batch tx decode.RedeemAll = %d err=%v, want 3", len(reds), err)
	}
	if len(simMock.seenBatchFund) != 1 || simMock.seenBatchFund[0] != owner || simMock.seenBatchLengths[0] != 3 {
		t.Fatalf("expected SimulateRedemptionBatch(Funder=owner, len=3), got funds=%v lens=%v", simMock.seenBatchFund, simMock.seenBatchLengths)
	}

	// Restarting the executor still skips previously staged schedules.
	restarted, err := NewExecutor(ExecutorConfig{Reader: reader, Registry: reg, Simulator: simMock, Signer: signer, Clock: nowFn})
	if err != nil {
		t.Fatal(err)
	}
	dueAgain, err := restarted.PayDue(ctx, schedule)
	if err != nil {
		t.Fatalf("PayDue dedup: %v", err)
	}
	if len(dueAgain.Paid) != 0 || len(dueAgain.SkippedGrantIDs) != 3 {
		t.Fatalf("expected 0 paid and 3 skipped on retry, got paid=%d skipped=%d", len(dueAgain.Paid), len(dueAgain.SkippedGrantIDs))
	}

	// --- Part C: Periodic Batch Refusal -> Clean Single-Grant Fallback (batching.md:136) ---
	nowUnix += 86_400 // advance to period 1
	rpcMock.blockTime = nowUnix
	simMock.refuseBatch = true
	simMock.refuseRecipient = r2 // grant #2 fails even individually; #1 and #3 must succeed!

	fbRes, err := exec.PayDue(ctx, schedule)
	if err != nil {
		t.Fatalf("PayDue fallback: %v", err)
	}
	if !fbRes.BatchFallbackUsed || fbRes.BatchTxCount != 0 || fbRes.SingleTxCount != 2 {
		t.Fatalf("unexpected fallback summary: fallback=%v batch=%d single=%d", fbRes.BatchFallbackUsed, fbRes.BatchTxCount, fbRes.SingleTxCount)
	}
	if len(fbRes.Paid) != 3 {
		t.Fatalf("expected 3 individual results after fallback, got %d", len(fbRes.Paid))
	}
	if fbRes.Paid[0].Err != nil || fbRes.Paid[0].Batched {
		t.Fatalf("pg-1 should succeed individually: %+v", fbRes.Paid[0])
	}
	if !errors.Is(fbRes.Paid[1].Err, sim.ErrReverted) || fbRes.Paid[1].Batched {
		t.Fatalf("pg-2 should fail with ErrReverted: %+v", fbRes.Paid[1])
	}
	if fbRes.Paid[2].Err != nil || fbRes.Paid[2].Batched {
		t.Fatalf("pg-3 should succeed individually: %+v", fbRes.Paid[2])
	}
	if fbRes.Paid[0].TxHash == fbRes.Paid[2].TxHash || fbRes.Paid[0].Nonce == fbRes.Paid[2].Nonce {
		t.Fatalf("individual fallback txs must have distinct hashes and nonces")
	}
}

func TestBuildPermissionRequestX402Budget(t *testing.T) {
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	_, owner := makeKey(t)
	_, sess := makeKey(t)
	g := build.Grant{Owner: owner, Session: sess, Token: usdc.Address, PeriodAmount: core.UnitsFromUint64(5_000_000),
		PeriodSeconds: 86_400, Start: 1_750_000_000, Expiry: 1_760_000_000, X402: true}
	pr, err := BuildPermissionRequest(core.Sepolia, reg, g)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Kind != KindX402 || pr.PermissionType != "erc20-token-periodic" || !pr.BridgeRequest.X402 || len(pr.BridgeRequest.Recipients) != 0 || len(pr.Enforcers) != 4 {
		t.Fatalf("x402 request = %+v", pr)
	}
	var wire struct {
		Rules []struct{ Type string } `json:"rules"`
	}
	if err := json.Unmarshal(pr.RawJSON, &wire); err != nil || len(wire.Rules) != 1 || wire.Rules[0].Type != "expiry" {
		t.Fatalf("rules = %+v, %v", wire.Rules, err)
	}
	nonce := core.ZeroUnits()
	g.Nonce = &nonce
	cs, err := g.Caveats()
	if err != nil || len(cs) != 4 {
		t.Fatalf("caveats = %v, %v", cs, err)
	}
	for _, c := range cs {
		if c.Enforcer == registry.FrameworkAddress(registry.AllowedCalldataEnforcer) {
			t.Fatal("x402 budget carries a recipient caveat")
		}
	}
	// An x402 budget never redeems directly: it has no recipient to pay.
	bad := g
	bad.Recipients = []core.Address{owner}
	if _, err := BuildPermissionRequest(core.Sepolia, reg, bad); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("x402 with recipient: err = %v", err)
	}
	weth, _ := reg.BySymbol("WETH")
	bad = g
	bad.Token = weth.Address
	if _, err := BuildPermissionRequest(core.Sepolia, reg, bad); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("x402 with WETH: err = %v", err)
	}
	if KindOf(g) != KindX402 {
		t.Fatal("KindOf")
	}
}

func TestX402GrantIntakeAndStatePinFrameworkRuntime(t *testing.T) {
	ctx := t.Context()
	reg, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	ownerKey, owner := makeKey(t)
	_, session := makeKey(t)
	nonce, salt := core.ZeroUnits(), core.UnitsFromUint64(123)
	g := build.Grant{Owner: owner, Session: session, Token: usdc.Address, PeriodAmount: core.UnitsFromUint64(500_000),
		PeriodSeconds: 86_400, Start: 1_750_000_000, Expiry: 1_760_000_000, Nonce: &nonce, Salt: &salt, X402: true}
	rpc := newFakeGrantRPC(t, core.Sepolia, g.Start+100)
	rpc.codeByAddr[owner] = eip7702Designator(registry.FrameworkAddress(registry.EIP7702StatelessDeleGator))
	reader, err := read.NewReader(rpc, core.Sepolia, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, d := signReturnedGrantJSON(t, core.Sepolia, ownerKey, g, false)
	rpc.availByHash[d.Hash()] = g.PeriodAmount.BigInt()
	vg, err := VerifyReturnedGrant(ctx, reader, reg, "grant-x402", g, raw)
	if err != nil {
		t.Fatal(err)
	}
	state, err := ReadGrantState(ctx, reader, vg, nil)
	if err != nil || !state.Active() || state.Available != g.PeriodAmount || state.Head.Number != vg.VerifiedAtBlock {
		t.Fatalf("x402 grant state = %+v, err = %v", state, err)
	}
	for _, name := range []string{
		registry.DelegationManager, registry.EIP7702StatelessDeleGator, registry.ERC20PeriodTransferEnforcer,
		registry.ValueLteEnforcer, registry.TimestampEnforcer, registry.NonceEnforcer,
		registry.AllowedTargetsEnforcer, registry.ExactCalldataEnforcer, registry.ERC20TransferAmountEnforcer, registry.RedeemerEnforcer,
	} {
		t.Run(name, func(t *testing.T) {
			addr := registry.FrameworkAddress(name)
			code := rpc.codeByAddr[addr]
			defer func() { rpc.codeByAddr[addr] = code }()
			rpc.codeByAddr[addr] = nil
			if _, err := VerifyReturnedGrant(ctx, reader, reg, "grant-x402", g, raw); !errors.Is(err, ErrFrameworkCode) {
				t.Fatalf("intake with missing %s: %v", name, err)
			}
			rpc.codeByAddr[addr] = append(bytes.Clone(code), 0)
			if _, err := ReadGrantState(ctx, reader, vg, nil); !errors.Is(err, ErrFrameworkCode) {
				t.Fatalf("state with different %s runtime: %v", name, err)
			}
		})
	}
}
