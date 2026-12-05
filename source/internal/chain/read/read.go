// Package read implements header-verified, EIP-1898 canonical-hash-pinned
// Ethereum chain probes, pinned read passes, mined transaction verification,
// EIP-7910 fork checks, and the opt-in Helios light-client profile (DA-13).
package read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

const (
	// probeDeadAddress is a synthetic address used solely during RPC setup probes to
	// confirm the node supports EIP-1898 {blockHash, requireCanonical: true} (Spec §7).
	probeDeadAddress = "0x000000000000000000000000000000000000dead"
	// maxReorgAttempts permits one retry on non-canonical / reorged block hash (-32000/-32001).
	maxReorgAttempts = 2
)

var (
	// ErrBadResponse indicates a malformed or non-canonical JSON-RPC result payload.
	ErrBadResponse = errors.New("chain read: malformed RPC response")
	// ErrWrongChain indicates the RPC reported a chain ID different from the expected profile.
	ErrWrongChain = errors.New("chain read: RPC reported unexpected chain id")
	// ErrHeaderHash indicates local types.Header.Hash() did not match the RPC's reported block hash.
	ErrHeaderHash = errors.New("chain read: reported block hash does not match header")
	// ErrEIP1898Unsupported indicates the RPC refused EIP-1898 {blockHash, requireCanonical: true}.
	ErrEIP1898Unsupported = errors.New("chain read: RPC does not support EIP-1898 blockHash pinning")
	// ErrReorg indicates the pinned block hash ceased to be canonical across retries.
	ErrReorg = errors.New("chain read: pinned block is no longer canonical")
	// ErrStale indicates the latest block header is older than the configured MaxHeadLag.
	ErrStale = errors.New("chain read: head is too old")
	// ErrWrongFork indicates EIP-7910 eth_config reported a fork ID mismatching local computation.
	ErrWrongFork = errors.New("chain read: RPC runs unexpected fork")
	// ErrNoBlock indicates the RPC returned null for a requested block.
	ErrNoBlock = errors.New("chain read: block not found")
	// ErrToken indicates an on-chain token contract failed code or decimals verification.
	ErrToken = errors.New("chain read: token does not match registry")
	// ErrInconsistent indicates the RPC returned mutually contradictory chain data.
	ErrInconsistent = errors.New("chain read: inconsistent RPC response")
	// ErrReverted indicates an eth_call contract read reverted on-chain.
	ErrReverted = errors.New("chain read: contract call reverted")
)

// Caller executes allow-listed read-only JSON-RPC methods (satisfied by *rpc.Client).
type Caller interface {
	Call(ctx context.Context, method string, args ...any) (json.RawMessage, error)
}

// BatchCaller is an optional batch interface satisfied by *rpc.Client.
type BatchCaller interface {
	CallBatch(ctx context.Context, calls []rpc.BatchCall) ([]rpc.BatchResult, error)
}

// BlockHashParam encodes an EIP-1898 canonical block-hash reference.
type BlockHashParam struct {
	BlockHash        string `json:"blockHash"`
	RequireCanonical bool   `json:"requireCanonical"`
}

// Head is a locally hash-verified Ethereum block header summary.
// HasBaseFee is false for a header from before London, which carries no base fee.
type Head struct {
	Number     uint64
	Hash       common.Hash
	TimeUnix   uint64
	BaseFeeWei core.Wei
	HasBaseFee bool
}

// BaseFeeString returns the base fee in wei as a decimal string, or "" when the header has none.
func (h Head) BaseFeeString() string {
	if !h.HasBaseFee {
		return ""
	}
	return h.BaseFeeWei.String()
}

// ProbeResult summarizes a verified chain ID, locally hashed latest header, and EIP-1898 probe.
type ProbeResult struct {
	ChainID             core.ChainID
	BlockNumber         uint64
	BlockHash           string
	BlockTimeUnix       uint64
	EIP1898OK           bool
	LightClientFallback bool
}

// BalanceObservation is a header-verified, EIP-1898 pinned native ETH balance observation.
type BalanceObservation struct {
	Address       core.Address
	ChainID       core.ChainID
	Wei           core.Wei
	FormattedETH  string
	BlockNumber   uint64
	BlockHash     string
	BlockTimeUnix uint64
	HeaderAgeSec  int64
	SourceLabel   string
}

// Service runs Slice 1 verified RPC setup probes and native ETH balance reads over egress.RPCEndpoint.
type Service struct {
	clock func() time.Time
}

// NewService constructs a chain read Service using time.Now for header-age calculation.
func NewService() *Service {
	return &Service{clock: time.Now}
}

// NewServiceWithClock constructs a chain read Service with a custom clock for deterministic tests.
func NewServiceWithClock(clock func() time.Time) *Service {
	if clock == nil {
		clock = time.Now
	}
	return &Service{clock: clock}
}

// ProbeRPC validates expectedChain (the chain table; each listed mainnet refused), verifies eth_chainId,
// locally hashes the latest block header via go-ethereum types.Header.Hash(), and verifies EIP-1898
// {blockHash, requireCanonical: true} support using a synthetic dead address.
func (s *Service) ProbeRPC(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID) (ProbeResult, error) {
	if err := expectedChain.Validate(); err != nil {
		return ProbeResult{}, err
	}
	client, err := rpc.New(ep)
	if err != nil {
		return ProbeResult{}, err
	}
	return ProbeWithCaller(ctx, client, expectedChain)
}

// ProbeRPCWithOptions runs ProbeRPC, or uses the opt-in Helios light-client Reader when
// lightClient is true (probing EIP-1898 first and falling back only on -32602 with end-of-pass
// Header.Hash() verification).
func (s *Service) ProbeRPCWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, lightClient bool) (ProbeResult, error) {
	if !lightClient || expectedChain != core.Sepolia || ep == nil || ep.Class() != egress.ClassLoopbackHTTP {
		return s.ProbeRPC(ctx, ep, expectedChain)
	}
	if err := expectedChain.Validate(); err != nil {
		return ProbeResult{}, err
	}
	client, err := rpc.New(ep)
	if err != nil {
		return ProbeResult{}, err
	}
	nowFn := time.Now
	if s != nil && s.clock != nil {
		nowFn = s.clock
	}
	opts := DefaultProfileOptions(expectedChain, true)
	opts.Clock = nowFn
	reader, err := NewReader(client, expectedChain, opts)
	if err != nil {
		return ProbeResult{}, err
	}
	return reader.Probe(ctx)
}

// ReadBalance validates expectedChain, verifies eth_chainId, locally hashes the latest header,
// reads eth_getBalance pinned to {blockHash, requireCanonical: true} (retrying once on -32000/-32001),
// and formats native ETH from integer wei using big.Int.
func (s *Service) ReadBalance(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, addr core.Address) (BalanceObservation, error) {
	if err := expectedChain.Validate(); err != nil {
		return BalanceObservation{}, err
	}
	client, err := rpc.New(ep)
	if err != nil {
		return BalanceObservation{}, err
	}
	nowFn := time.Now
	if s != nil && s.clock != nil {
		nowFn = s.clock
	}
	return ReadBalanceWithCaller(ctx, client, expectedChain, addr, nowFn)
}

// ReadBalanceWithOptions reads a header-verified native ETH balance using the opt-in Helios
// light-client Reader when lightClient is true.
func (s *Service) ReadBalanceWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, addr core.Address, lightClient bool) (BalanceObservation, error) {
	if !lightClient || expectedChain != core.Sepolia || ep == nil || ep.Class() != egress.ClassLoopbackHTTP {
		return s.ReadBalance(ctx, ep, expectedChain, addr)
	}
	if err := expectedChain.Validate(); err != nil {
		return BalanceObservation{}, err
	}
	client, err := rpc.New(ep)
	if err != nil {
		return BalanceObservation{}, err
	}
	nowFn := time.Now
	if s != nil && s.clock != nil {
		nowFn = s.clock
	}
	opts := DefaultProfileOptions(expectedChain, true)
	opts.Clock = nowFn
	reader, err := NewReader(client, expectedChain, opts)
	if err != nil {
		return BalanceObservation{}, err
	}
	var wei core.Wei
	head, err := reader.RunPass(ctx, func(ctx context.Context, pass *ReadPass) error {
		var bErr error
		wei, bErr = pass.Balance(ctx, addr)
		return bErr
	})
	if err != nil {
		return BalanceObservation{}, err
	}
	var ageSec int64
	if nowUnix := nowFn().Unix(); nowUnix > 0 && uint64(nowUnix) > head.TimeUnix {
		diff := uint64(nowUnix) - head.TimeUnix
		if diff <= math.MaxInt64 {
			ageSec = int64(diff)
		} else {
			ageSec = math.MaxInt64
		}
	}
	return BalanceObservation{
		Address:       addr,
		ChainID:       expectedChain,
		Wei:           wei,
		FormattedETH:  core.FormatETH(wei),
		BlockNumber:   head.Number,
		BlockHash:     head.Hash.Hex(),
		BlockTimeUnix: head.TimeUnix,
		HeaderAgeSec:  ageSec,
		SourceLabel:   "Helios light client",
	}, nil
}

// ProbeWithCaller executes the full chain ID + local header hash + EIP-1898 probe over Caller.
func ProbeWithCaller(ctx context.Context, caller Caller, expectedChain core.ChainID) (ProbeResult, error) {
	if err := expectedChain.Validate(); err != nil {
		return ProbeResult{}, err
	}
	if caller == nil {
		return ProbeResult{}, rpc.ErrEndpoint
	}
	if err := checkChain(ctx, caller, expectedChain); err != nil {
		return ProbeResult{}, err
	}

	var head Head
	for attempt := 0; attempt < maxReorgAttempts; attempt++ {
		var err error
		head, err = FetchVerifiedHeader(ctx, caller, "latest")
		if err != nil {
			return ProbeResult{}, err
		}
		_, err = balanceAtPinnedHash(ctx, caller, probeDeadAddress, head.Hash)
		if errors.Is(err, ErrReorg) && attempt+1 < maxReorgAttempts {
			continue
		}
		if err != nil {
			return ProbeResult{}, err
		}
		return ProbeResult{
			ChainID:       expectedChain,
			BlockNumber:   head.Number,
			BlockHash:     head.Hash.Hex(),
			BlockTimeUnix: head.TimeUnix,
			EIP1898OK:     true,
		}, nil
	}
	return ProbeResult{}, ErrReorg
}

// ReadBalanceWithCaller reads a header-verified, EIP-1898 pinned native ETH balance over Caller.
func ReadBalanceWithCaller(
	ctx context.Context,
	caller Caller,
	expectedChain core.ChainID,
	addr core.Address,
	nowFn func() time.Time,
) (BalanceObservation, error) {
	if err := expectedChain.Validate(); err != nil {
		return BalanceObservation{}, err
	}
	if caller == nil {
		return BalanceObservation{}, rpc.ErrEndpoint
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if err := checkChain(ctx, caller, expectedChain); err != nil {
		return BalanceObservation{}, err
	}

	addrHex := addr.LowerHex()
	for attempt := 0; attempt < maxReorgAttempts; attempt++ {
		head, err := FetchVerifiedHeader(ctx, caller, "latest")
		if err != nil {
			return BalanceObservation{}, err
		}
		wei, err := balanceAtPinnedHash(ctx, caller, addrHex, head.Hash)
		if errors.Is(err, ErrReorg) && attempt+1 < maxReorgAttempts {
			continue
		}
		if err != nil {
			return BalanceObservation{}, err
		}
		var ageSec int64
		if nowUnix := nowFn().Unix(); nowUnix > 0 && uint64(nowUnix) > head.TimeUnix {
			diff := uint64(nowUnix) - head.TimeUnix
			if diff <= math.MaxInt64 {
				ageSec = int64(diff)
			} else {
				ageSec = math.MaxInt64
			}
		}
		return BalanceObservation{
			Address:       addr,
			ChainID:       expectedChain,
			Wei:           wei,
			FormattedETH:  core.FormatETH(wei),
			BlockNumber:   head.Number,
			BlockHash:     head.Hash.Hex(),
			BlockTimeUnix: head.TimeUnix,
			HeaderAgeSec:  ageSec,
			SourceLabel:   "RPC-reported",
		}, nil
	}
	return BalanceObservation{}, ErrReorg
}

// ReadHead validates expectedChain, verifies eth_chainId and returns the locally hashed latest header.
func (s *Service) ReadHead(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID) (Head, error) {
	if err := expectedChain.Validate(); err != nil {
		return Head{}, err
	}
	client, err := rpc.New(ep)
	if err != nil {
		return Head{}, err
	}
	return ReadHeadWithCaller(ctx, client, expectedChain)
}

// ReadHeadWithCaller checks the chain ID over Caller, then fetches and verifies the latest header.
func ReadHeadWithCaller(ctx context.Context, caller Caller, expectedChain core.ChainID) (Head, error) {
	if err := expectedChain.Validate(); err != nil {
		return Head{}, err
	}
	if caller == nil {
		return Head{}, rpc.ErrEndpoint
	}
	if err := checkChain(ctx, caller, expectedChain); err != nil {
		return Head{}, err
	}
	return FetchVerifiedHeader(ctx, caller, "latest")
}

// FetchVerifiedHeader calls eth_getBlockByNumber(blockTag, false) and verifies locally
// that types.Header.Hash() equals the RPC's reported block hash.
func FetchVerifiedHeader(ctx context.Context, caller Caller, blockTag string) (Head, error) {
	raw, err := caller.Call(ctx, "eth_getBlockByNumber", blockTag, false)
	if err != nil {
		return Head{}, err
	}
	return VerifyHeaderJSON(raw)
}

// VerifyHeaderJSON decodes an eth_getBlockByNumber JSON object and checks types.Header.Hash()
// against the reported hash field using go-ethereum v1.17.10 (including Amsterdam fields).
func VerifyHeaderJSON(raw json.RawMessage) (Head, error) {
	_, head, err := decodeFullHeader(raw)
	if err != nil {
		if errors.Is(err, ErrNoBlock) {
			return Head{}, ErrBadResponse
		}
		return Head{}, err
	}
	return head, nil
}

func decodeFullHeader(raw json.RawMessage) (*types.Header, Head, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, Head{}, ErrNoBlock
	}
	if trimmed[0] != '{' {
		return nil, Head{}, ErrBadResponse
	}

	var header types.Header
	if err := json.Unmarshal(trimmed, &header); err != nil {
		return nil, Head{}, ErrBadResponse
	}
	var reported struct {
		Hash *common.Hash `json:"hash"`
	}
	if err := json.Unmarshal(trimmed, &reported); err != nil || reported.Hash == nil ||
		header.Number == nil || !header.Number.IsUint64() {
		return nil, Head{}, ErrBadResponse
	}
	if header.Hash() != *reported.Hash {
		return nil, Head{}, ErrHeaderHash
	}
	var baseFee core.Wei
	if header.BaseFee != nil {
		bf, err := core.WeiFromBigInt(header.BaseFee)
		if err != nil {
			return nil, Head{}, ErrBadResponse
		}
		baseFee = bf
	}
	head := Head{
		Number:     header.Number.Uint64(),
		Hash:       *reported.Hash,
		TimeUnix:   header.Time,
		BaseFeeWei: baseFee,
		HasBaseFee: header.BaseFee != nil,
	}
	return &header, head, nil
}

func checkChain(ctx context.Context, caller Caller, expected core.ChainID) error {
	raw, err := caller.Call(ctx, "eth_chainId")
	if err != nil {
		return err
	}
	return verifyChainIDRaw(raw, expected)
}

func verifyChainIDRaw(raw json.RawMessage, expected core.ChainID) error {
	val, err := parseQuantity(raw, 64)
	if err != nil {
		return err
	}
	reported := core.ChainID(val.Uint64())
	if err := reported.Validate(); errors.Is(err, core.ErrMainnetRefused) {
		return fmt.Errorf("%w: %w", ErrWrongChain, err)
	}
	if reported != expected {
		return fmt.Errorf("%w: got %d, want %d", ErrWrongChain, uint64(reported), uint64(expected))
	}
	return nil
}

func balanceAtPinnedHash(ctx context.Context, caller Caller, addrHex string, blockHash common.Hash) (core.Wei, error) {
	raw, err := caller.Call(ctx, "eth_getBalance", addrHex, BlockHashParam{
		BlockHash:        blockHash.Hex(),
		RequireCanonical: true,
	})
	if err != nil {
		var rem *rpc.RemoteError
		if errors.As(err, &rem) {
			switch rem.Code {
			case -32601, -32004, -32602:
				return core.Wei{}, fmt.Errorf("%w: code %d", ErrEIP1898Unsupported, rem.Code)
			case -32000, -32001:
				return core.Wei{}, fmt.Errorf("%w: code %d", ErrReorg, rem.Code)
			}
		}
		return core.Wei{}, err
	}
	weiBig, err := parseQuantity(raw, 256)
	if err != nil {
		return core.Wei{}, err
	}
	wei, err := core.WeiFromBigInt(weiBig)
	if err != nil {
		return core.Wei{}, ErrBadResponse
	}
	return wei, nil
}

// parseQuantity strictly decodes a JSON-RPC hex quantity ("0x0" or "0x[1-9a-fA-F][0-9a-fA-F]*")
// fitting within bits unsigned bits, rejecting leading zeros, underscores, and signs.
func parseQuantity(raw json.RawMessage, bits int) (*big.Int, error) {
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, ErrBadResponse
	}
	if len(encoded) < 3 || encoded[0] != '0' || encoded[1] != 'x' {
		return nil, ErrBadResponse
	}
	hexPart := encoded[2:]
	if len(hexPart) > 1 && hexPart[0] == '0' {
		return nil, ErrBadResponse
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !ok {
			return nil, ErrBadResponse
		}
	}
	value, ok := new(big.Int).SetString(hexPart, 16)
	if !ok || value.Sign() < 0 || value.BitLen() > bits {
		return nil, ErrBadResponse
	}
	return value, nil
}
