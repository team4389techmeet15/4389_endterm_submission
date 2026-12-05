package session

import (
	"bytes"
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
	"time"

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

// GasCap is the hard upper bound on session delegate transaction gas limits.
const GasCap uint64 = 1 << 24

var (
	// ErrInvalidRequest indicates missing signer dependencies or malformed request inputs.
	ErrInvalidRequest = errors.New("session: invalid request")
	// ErrRefused indicates the signer refused a transaction outside strict
	// DelegationManager redeemDelegations bounds for this session delegate.
	ErrRefused = errors.New("session: transaction refused; signer signs only DelegationManager redemptions delegated to it")
	// ErrGasFunds indicates the session delegate lacks ETH to pay the maximum transaction fee.
	ErrGasFunds = errors.New("session: delegate has insufficient ETH for network fee")
	// ErrFeeCapExceeded indicates gasLimit * maxFee exceeded the configured FeeCapWei.
	ErrFeeCapExceeded = errors.New("session: maximum fee exceeds configured fee cap")
	// ErrGasCapExceeded indicates estimated or requested gas exceeded GasCap.
	ErrGasCapExceeded = errors.New("session: gas limit exceeds cap")
	// ErrBroadcastMismatch indicates the broadcast RPC returned a transaction hash differing from the signed tx.
	ErrBroadcastMismatch = errors.New("session: broadcast RPC returned mismatched transaction hash")
)

// SignerConfig configures a strict session delegate Signer.
type SignerConfig struct {
	Keys      *KeyManager
	Nonces    NonceStore
	Reader    read.Caller
	Broadcast *rpc.BroadcastClient
	Clock     func() time.Time
}

// Signer signs and broadcasts MetaMask Delegation Framework v1.3.0 redemptions
// using a Keychain-protected session delegate key (DA-08), persisted nonces,
// and a PurposeBroadcast *rpc.BroadcastClient.
type Signer struct {
	keys      *KeyManager
	nonces    NonceStore
	reader    read.Caller
	broadcast *rpc.BroadcastClient
	clock     func() time.Time
	mu        sync.Mutex
}

// NewSigner constructs a strict Signer. All four dependencies (Keys, Nonces,
// Reader, Broadcast) are mandatory.
func NewSigner(cfg SignerConfig) (*Signer, error) {
	if cfg.Keys == nil {
		return nil, fmt.Errorf("%w: missing KeyManager", ErrInvalidRequest)
	}
	if cfg.Nonces == nil {
		return nil, fmt.Errorf("%w: missing NonceStore", ErrNonceStoreUnavailable)
	}
	if cfg.Reader == nil {
		return nil, fmt.Errorf("%w: missing read caller", ErrInvalidRequest)
	}
	if cfg.Broadcast == nil {
		return nil, fmt.Errorf("%w: missing PurposeBroadcast client", ErrInvalidRequest)
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Signer{
		keys:      cfg.Keys,
		nonces:    cfg.Nonces,
		reader:    cfg.Reader,
		broadcast: cfg.Broadcast,
		clock:     clock,
	}, nil
}

// Keys returns the underlying KeyManager for delegate address queries.
func (s *Signer) Keys() *KeyManager { return s.keys }

// Nonces returns the underlying persisted NonceStore.
func (s *Signer) Nonces() NonceStore { return s.nonces }

// RedemptionTxRequest carries the validated unsigned redeemDelegations payload
// and optional fee parameters for SignAndBroadcastRedemption.
type RedemptionTxRequest struct {
	Owner               core.Address
	SecretRef           string
	RecordID            string
	GrantIDs            []string
	DispatchKeys        []string
	IntentEvidence      [32]byte
	Allowance           *AllowanceSpend
	ApprovalPayloadHash [32]byte
	Payload             chain.Payload
	GasLimit            uint64
	MaxFee              core.Units
	PriorityFee         core.Units
	FeeCapWei           *big.Int
}

// BroadcastResult holds the signed EIP-1559 transaction details after
// PurposeBroadcast submission and nonce persistence.
type BroadcastResult struct {
	TxHash      [32]byte
	Signer      core.Address
	Nonce       uint64
	GasLimit    uint64
	MaxFee      core.Units
	PriorityFee core.Units
	RawTx       []byte
	SignedTx    *types.Transaction
}

// SignAndBroadcastRedemption strictly validates that req.Payload is a zero-value
// DelegationManager.redeemDelegations call whose every delegation targets this
// session delegate key, allocates nonce = max(persistedNext, latestOnchain)
// using strictly "latest" (Helios-compatible), signs an EIP-1559 type-2
// transaction via types.LatestSignerForChainID while wiping key material
// immediately, and broadcasts strictly through *rpc.BroadcastClient.
func (s *Signer) SignAndBroadcastRedemption(ctx context.Context, req RedemptionTxRequest) (BroadcastResult, error) {
	if s == nil || s.keys == nil || s.nonces == nil || s.reader == nil || s.broadcast == nil {
		return BroadcastResult{}, ErrInvalidRequest
	}
	if err := req.Payload.ChainID.Validate(); err != nil {
		return BroadcastResult{}, fmt.Errorf("%w: %w", ErrRefused, err)
	}
	if req.Owner.IsZero() {
		return BroadcastResult{}, fmt.Errorf("%w: missing owner address", ErrRefused)
	}
	if req.FeeCapWei != nil && req.FeeCapWei.Sign() < 0 {
		return BroadcastResult{}, fmt.Errorf("%w: negative fee cap", ErrInvalidRequest)
	}
	req.Payload.Data = bytes.Clone(req.Payload.Data)
	if req.ApprovalPayloadHash == ([32]byte{}) || req.Payload.Hash() != req.ApprovalPayloadHash {
		return BroadcastResult{}, fmt.Errorf("%w: payload hash does not match approval", ErrRefused)
	}

	dmAddr := registry.FrameworkAddress(registry.DelegationManager)
	if req.Payload.To != dmAddr || !req.Payload.Value.IsZero() {
		return BroadcastResult{}, fmt.Errorf("%w: target must be DelegationManager with zero ETH value", ErrRefused)
	}

	signerAddr, err := s.keys.AddressWithRef(ctx, req.Payload.ChainID, req.Owner, req.SecretRef)
	if err != nil {
		return BroadcastResult{}, err
	}
	if signerAddr.IsZero() || signerAddr == req.Owner {
		return BroadcastResult{}, fmt.Errorf("%w: invalid session delegate address", ErrRefused)
	}
	if req.Payload.From != signerAddr {
		return BroadcastResult{}, fmt.Errorf("%w: payload sender does not match session delegate", ErrRefused)
	}

	if err := validateRedemptionCalldata(req.Payload.Data, req.Owner, signerAddr); err != nil {
		return BroadcastResult{}, err
	}

	// Read chain state strictly via "latest" (never "pending" for Helios compatibility).
	latestNonce, err := readLatestNonce(ctx, s.reader, signerAddr)
	if err != nil {
		return BroadcastResult{}, err
	}
	sessionBal, err := readLatestBalance(ctx, s.reader, signerAddr)
	if err != nil {
		return BroadcastResult{}, err
	}
	gasLimit, maxFee, tipFee, err := s.resolveFees(ctx, req)
	if err != nil {
		return BroadcastResult{}, err
	}

	maxTotalFee := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), maxFee.BigInt())
	if req.FeeCapWei != nil && maxTotalFee.Cmp(req.FeeCapWei) > 0 {
		return BroadcastResult{}, fmt.Errorf("%w: max fee %s wei exceeds cap %s wei", ErrFeeCapExceeded, maxTotalFee, req.FeeCapWei)
	}
	if sessionBal.BigInt().Cmp(maxTotalFee) < 0 {
		return BroadcastResult{}, fmt.Errorf("%w: delegate balance %s wei < max fee %s wei", ErrGasFunds, sessionBal.String(), maxTotalFee)
	}

	// Keep dispatches ordered within this instance. SQLite stages the signed
	// bytes and nonce together across instances, without a lock over RPC I/O.
	s.mu.Lock()
	defer s.mu.Unlock()

	state, err := s.nonces.LoadNonceState(ctx, req.Payload.ChainID, signerAddr)
	if err != nil {
		return BroadcastResult{}, err
	}
	nonce := max(state.NextNonce, latestNonce)
	if nonce == ^uint64(0) {
		return BroadcastResult{}, ErrInvalidRequest
	}

	var signedTx *types.Transaction
	var rawTx []byte
	toCommon := common.Address(dmAddr)
	chainIDBig := new(big.Int).SetUint64(uint64(req.Payload.ChainID))

	err = s.keys.withPrivateKey(ctx, req.Payload.ChainID, req.Owner, req.SecretRef, func(addr core.Address, priv *ecdsa.PrivateKey) error {
		if addr != signerAddr {
			return fmt.Errorf("%w: delegate key changed", ErrRefused)
		}
		dynTx := &types.DynamicFeeTx{
			ChainID:   chainIDBig,
			Nonce:     nonce,
			GasTipCap: tipFee.BigInt(),
			GasFeeCap: maxFee.BigInt(),
			Gas:       gasLimit,
			To:        &toCommon,
			Value:     new(big.Int), // strictly zero ETH
			Data:      bytes.Clone(req.Payload.Data),
		}
		tx, signErr := types.SignNewTx(priv, types.LatestSignerForChainID(chainIDBig), dynTx)
		if signErr != nil {
			return fmt.Errorf("session: sign EIP-1559 tx: %w", signErr)
		}
		raw, encErr := tx.MarshalBinary()
		if encErr != nil {
			return fmt.Errorf("session: encode signed tx: %w", encErr)
		}
		signedTx = tx
		rawTx = raw
		return nil
	})
	if err != nil {
		return BroadcastResult{}, err
	}

	pending := PendingTx{
		ChainID:        req.Payload.ChainID,
		Signer:         signerAddr,
		Nonce:          nonce,
		TxHash:         [32]byte(signedTx.Hash()),
		PayloadHash:    req.ApprovalPayloadHash,
		RecordID:       req.RecordID,
		GrantIDs:       slices.Clone(req.GrantIDs),
		DispatchKeys:   req.DispatchKeys,
		IntentEvidence: req.IntentEvidence,
		Allowance:      req.Allowance,
		RawTx:          rawTx,
		GasLimit:       gasLimit,
		GasFeeCap:      maxFee,
		GasTipCap:      tipFee,
		StagedAt:       s.clock(),
	}
	if err := s.nonces.StageTransaction(ctx, pending, latestNonce); err != nil {
		return BroadcastResult{}, err
	}

	return BroadcastResult{
		TxHash:      pending.TxHash,
		Signer:      signerAddr,
		Nonce:       nonce,
		GasLimit:    gasLimit,
		MaxFee:      maxFee,
		PriorityFee: tipFee,
		RawTx:       bytes.Clone(rawTx),
		SignedTx:    signedTx,
	}, s.broadcastPending(ctx, pending)
}

// RetryPending resends the same signed bytes for the named staged transaction.
// A different transaction at that nonce is never signed as part of recovery.
func (s *Signer) RetryPending(ctx context.Context, chainID core.ChainID, owner core.Address, secretRef string, hash [32]byte) error {
	if hash == ([32]byte{}) {
		return ErrInvalidRequest
	}
	addr, err := s.keys.AddressWithRef(ctx, chainID, owner, secretRef)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.nonces.LoadNonceState(ctx, chainID, addr)
	if err != nil {
		return err
	}
	for _, pending := range state.Pending {
		if pending.TxHash != hash {
			continue
		}
		latest, err := readLatestNonce(ctx, s.reader, addr)
		if err != nil {
			return err
		}
		if pending.Nonce < latest {
			return s.nonces.MarkConfirmed(ctx, chainID, addr, latest)
		}
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(pending.RawTx); err != nil || [32]byte(tx.Hash()) != hash {
			return ErrRefused
		}
		return s.broadcastPending(ctx, pending)
	}
	return ErrInvalidRequest
}

func (s *Signer) broadcastPending(ctx context.Context, pending PendingTx) error {
	reportedHash, err := s.broadcast.SendRawTransaction(ctx, hexutil.Encode(pending.RawTx))
	if err != nil {
		return err
	}
	if !strings.EqualFold(reportedHash, common.Hash(pending.TxHash).Hex()) {
		return ErrBroadcastMismatch
	}
	return s.nonces.AcknowledgeTransaction(ctx, pending.ChainID, pending.Signer, pending.Nonce, pending.TxHash)
}

// SyncConfirmedNonces reads the delegate's "latest" on-chain nonce and marks
// all lower nonces confirmed in NonceStore.
func (s *Signer) SyncConfirmedNonces(ctx context.Context, chainID core.ChainID, owner core.Address, secretRef string) (uint64, error) {
	if s == nil || s.keys == nil || s.nonces == nil || s.reader == nil {
		return 0, ErrInvalidRequest
	}
	signerAddr, err := s.keys.AddressWithRef(ctx, chainID, owner, secretRef)
	if err != nil {
		return 0, err
	}
	latest, err := readLatestNonce(ctx, s.reader, signerAddr)
	if err != nil {
		return 0, err
	}
	if err := s.nonces.MarkConfirmed(ctx, chainID, signerAddr, latest); err != nil {
		return 0, err
	}
	return latest, nil
}

func validateRedemptionCalldata(data []byte, owner, signer core.Address) error {
	reds, err := decode.RedeemAll(data)
	if err != nil || len(reds) == 0 || len(reds) > decode.MaxBatch {
		return fmt.Errorf("%w: calldata is not canonical redeemDelegations", ErrRefused)
	}
	for i, red := range reds {
		if len(red.Delegations) != 1 {
			return fmt.Errorf("%w: redemption %d must carry exactly one delegation", ErrRefused, i)
		}
		d := red.Delegations[0]
		if d.Delegate != signer {
			return fmt.Errorf("%w: redemption %d targets foreign delegate", ErrRefused, i)
		}
		if d.Delegator != owner {
			return fmt.Errorf("%w: redemption %d delegator mismatch", ErrRefused, i)
		}
		if len(d.Signature) == 0 {
			return fmt.Errorf("%w: redemption %d missing owner signature", ErrRefused, i)
		}
	}
	return nil
}

func (s *Signer) resolveFees(ctx context.Context, req RedemptionTxRequest) (uint64, core.Units, core.Units, error) {
	gasLimit := req.GasLimit
	if gasLimit == 0 {
		est, err := estimateRedemptionGas(ctx, s.reader, req.Payload)
		if err != nil {
			return 0, core.Units{}, core.Units{}, err
		}
		if est == 0 || est > GasCap {
			return 0, core.Units{}, core.Units{}, ErrGasCapExceeded
		}
		gasLimit = (est*6 + 4) / 5 // ceil(1.2 * est)
	}
	if gasLimit == 0 || gasLimit > GasCap {
		return 0, core.Units{}, core.Units{}, ErrGasCapExceeded
	}

	tip := req.PriorityFee
	maxFee := req.MaxFee
	if maxFee.IsZero() {
		head, err := read.FetchVerifiedHeader(ctx, s.reader, "latest")
		if err != nil {
			return 0, core.Units{}, core.Units{}, fmt.Errorf("session: fetch latest header: %w", err)
		}
		if tip.IsZero() {
			t, err := readPriorityFee(ctx, s.reader)
			if err != nil {
				return 0, core.Units{}, core.Units{}, err
			}
			tip = t
		}
		maxFeeBig := new(big.Int).Add(new(big.Int).Lsh(head.BaseFeeWei.BigInt(), 1), tip.BigInt())
		mf, err := core.UnitsFromBigInt(maxFeeBig)
		if err != nil {
			return 0, core.Units{}, core.Units{}, fmt.Errorf("session: fee overflow: %w", err)
		}
		maxFee = mf
	}
	if tip.Cmp(maxFee) > 0 {
		return 0, core.Units{}, core.Units{}, fmt.Errorf("%w: priority fee exceeds max fee", ErrInvalidRequest)
	}
	return gasLimit, maxFee, tip, nil
}

func readLatestNonce(ctx context.Context, caller read.Caller, addr core.Address) (uint64, error) {
	raw, err := caller.Call(ctx, "eth_getTransactionCount", addr.LowerHex(), "latest")
	if err != nil {
		return 0, fmt.Errorf("session: eth_getTransactionCount: %w", err)
	}
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return 0, fmt.Errorf("session: malformed nonce response: %w", err)
	}
	n, err := hexutil.DecodeUint64(encoded)
	if err != nil {
		return 0, fmt.Errorf("session: malformed nonce hex: %w", err)
	}
	return n, nil
}

func readLatestBalance(ctx context.Context, caller read.Caller, addr core.Address) (core.Wei, error) {
	raw, err := caller.Call(ctx, "eth_getBalance", addr.LowerHex(), "latest")
	if err != nil {
		return core.Wei{}, fmt.Errorf("session: eth_getBalance: %w", err)
	}
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return core.Wei{}, fmt.Errorf("session: malformed balance response: %w", err)
	}
	v, err := hexutil.DecodeBig(encoded)
	if err != nil {
		return core.Wei{}, fmt.Errorf("session: malformed balance hex: %w", err)
	}
	wei, err := core.WeiFromBigInt(v)
	if err != nil {
		return core.Wei{}, fmt.Errorf("session: invalid balance: %w", err)
	}
	return wei, nil
}

func readPriorityFee(ctx context.Context, caller read.Caller) (core.Units, error) {
	raw, err := caller.Call(ctx, "eth_maxPriorityFeePerGas")
	if err != nil {
		return core.Units{}, fmt.Errorf("session: eth_maxPriorityFeePerGas: %w", err)
	}
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return core.Units{}, fmt.Errorf("session: malformed priority fee response: %w", err)
	}
	v, err := hexutil.DecodeBig(encoded)
	if err != nil {
		return core.Units{}, fmt.Errorf("session: malformed priority fee hex: %w", err)
	}
	return core.UnitsFromBigInt(v)
}

func estimateRedemptionGas(ctx context.Context, caller read.Caller, payload chain.Payload) (uint64, error) {
	callObj := map[string]any{
		"from":  payload.From.LowerHex(),
		"to":    payload.To.LowerHex(),
		"value": "0x0",
		"data":  "0x" + hex.EncodeToString(payload.Data),
	}
	raw, err := caller.Call(ctx, "eth_estimateGas", callObj)
	if err != nil {
		return 0, fmt.Errorf("session: eth_estimateGas: %w", err)
	}
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return 0, fmt.Errorf("session: malformed gas estimate: %w", err)
	}
	est, err := hexutil.DecodeUint64(encoded)
	if err != nil {
		return 0, fmt.Errorf("session: malformed gas estimate hex: %w", err)
	}
	return est, nil
}
