package read

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

const (
	// MaxHeadLag is the maximum permitted age of a synced chain head on Sepolia.
	MaxHeadLag = 120 * time.Second
	// DefaultLogChunk is the default eth_getLogs block span for full/archive RPCs.
	DefaultLogChunk uint64 = 50000
	// LightClientLogChunk is the default eth_getLogs block span for Helios light-client profiles.
	LightClientLogChunk uint64 = 500

	revertErrorCode         = 3
	methodNotFoundErrorCode = -32601
	invalidParamsErrorCode  = -32602
)

// SepoliaGenesisHash is the canonical Ethereum Sepolia genesis block hash.
var SepoliaGenesisHash = common.HexToHash("0x25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9")

// Sepolia fork schedule matching go-ethereum v1.17.10 params/chainspecs/sepolia.json.
var (
	sepoliaBlockForks = []uint64{1735371}
	sepoliaTimeForks  = []uint64{
		1677557088, // Shanghai
		1706655072, // Cancun
		1741159776, // Prague
		1760427360, // Osaka
		1761017184, // BPO1
		1761607008, // BPO2
		1791294816, // Amsterdam
	}
)

// ProfileOptions configures Reader behavior, including the opt-in Helios light-client profile.
type ProfileOptions struct {
	// LightClient enables the opt-in Helios light-client profile:
	// defaults LogChunk to 500, strictly uses "latest" nonces, probes EIP-1898
	// first, and falls back to pinned hex block number + end-of-pass Header.Hash()
	// verification ONLY when EIP-1898 returns JSON-RPC error -32602.
	LightClient bool
	// LogChunk bounds the block range per eth_getLogs query. When 0, defaults
	// to LightClientLogChunk (500) if LightClient is true or DefaultLogChunk (50000) otherwise.
	LogChunk uint64
	// MaxHeadLag rejects heads older than this duration when > 0 (default 0 on Anvil;
	// use MaxHeadLag = 120s for Sepolia profiles).
	MaxHeadLag time.Duration
	// Clock supplies current time for MaxHeadLag checks (defaults to time.Now).
	Clock func() time.Time
	// SkipUndeployedTokens lets StartCheck pass over a listed token whose
	// address holds no code and report it in AbsentTokens. Only chain 31337
	// honors it, because a plain local chain holds none of the listed token
	// contracts. Every other chain refuses such a token with ErrToken.
	SkipUndeployedTokens bool
}

// DefaultProfileOptions returns recommended read options for chainID.
func DefaultProfileOptions(chainID core.ChainID, lightClient bool) ProfileOptions {
	opts := ProfileOptions{
		LightClient: lightClient,
	}
	opts.LogChunk = opts.EffectiveLogChunk()
	if chainID == core.Sepolia {
		opts.MaxHeadLag = MaxHeadLag
	}
	return opts
}

// EffectiveLogChunk returns the configured LogChunk or the profile default.
func (o ProfileOptions) EffectiveLogChunk() uint64 {
	if o.LogChunk > 0 {
		return o.LogChunk
	}
	if o.LightClient {
		return LightClientLogChunk
	}
	return DefaultLogChunk
}

// CheckHeadLag enforces that head.TimeUnix is within maxLag of now.
func CheckHeadLag(head Head, now time.Time, maxLag time.Duration) error {
	if maxLag <= 0 {
		return nil
	}
	nowUnix := now.Unix()
	if nowUnix <= 0 || uint64(nowUnix) <= head.TimeUnix {
		return nil
	}
	age := time.Duration(uint64(nowUnix)-head.TimeUnix) * time.Second
	if age > maxLag {
		return fmt.Errorf("%w: block %d is %s old (limit %s)", ErrStale, head.Number, age, maxLag)
	}
	return nil
}

// SepoliaForkID computes the EIP-2124 / EIP-6122 4-byte fork checksum for Sepolia
// at (headNumber, headTime) using pure stdlib CRC32 IEEE.
func SepoliaForkID(genesisTime, headNumber, headTime uint64) [4]byte {
	hash := crc32.ChecksumIEEE(SepoliaGenesisHash.Bytes())
	var buf [8]byte
	for _, fork := range sepoliaBlockForks {
		if fork == 0 {
			continue
		}
		if fork <= headNumber {
			binary.BigEndian.PutUint64(buf[:], fork)
			hash = crc32.Update(hash, crc32.IEEETable, buf[:])
		} else {
			var out [4]byte
			binary.BigEndian.PutUint32(out[:], hash)
			return out
		}
	}
	for _, fork := range sepoliaTimeForks {
		if fork <= genesisTime {
			continue
		}
		if fork <= headTime {
			binary.BigEndian.PutUint64(buf[:], fork)
			hash = crc32.Update(hash, crc32.IEEETable, buf[:])
		} else {
			break
		}
	}
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], hash)
	return out
}

// Reader executes header-verified, pinned chain read passes against one allowed chain.
type Reader struct {
	caller       Caller
	chainID      core.ChainID
	opts         ProfileOptions
	useNumberPin atomic.Bool

	absentMu sync.Mutex
	absent   []registry.Token
}

// NewReader constructs a Reader bound to caller and an allowed chain (Sepolia or Anvil).
// Mainnet (chain ID 1) is hard-refused.
func NewReader(caller Caller, chainID core.ChainID, opts ProfileOptions) (*Reader, error) {
	if err := chainID.Validate(); err != nil {
		return nil, err
	}
	if caller == nil {
		return nil, rpc.ErrEndpoint
	}
	opts.LogChunk = opts.EffectiveLogChunk()
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	return &Reader{
		caller:  caller,
		chainID: chainID,
		opts:    opts,
	}, nil
}

// ChainID returns the bound chain ID.
func (r *Reader) ChainID() core.ChainID { return r.chainID }

// LightClient reports whether the Helios light-client profile is enabled.
func (r *Reader) LightClient() bool { return r.opts.LightClient }

// LogChunk returns the effective eth_getLogs block chunk size (500 on Helios, 50000 default).
func (r *Reader) LogChunk() uint64 { return r.opts.EffectiveLogChunk() }

// UseNumberPin reports whether the Helios light-client EIP-1898 (-32602) fallback is active.
func (r *Reader) UseNumberPin() bool { return r.useNumberPin.Load() }

// Probe verifies eth_chainId, locally hashes the latest header, checks MaxHeadLag,
// and probes EIP-1898 {blockHash, requireCanonical: true}.
//
// Normal RPCs (LightClient == false) hard-fail with ErrEIP1898Unsupported on -32602.
// Only when LightClient == true and EIP-1898 returns -32602 does Probe fall back to
// pinned hex block number plus end-of-pass Header.Hash() verification.
func (r *Reader) Probe(ctx context.Context) (ProbeResult, error) {
	if r == nil || r.caller == nil {
		return ProbeResult{}, rpc.ErrEndpoint
	}
	var res ProbeResult
	head, err := r.RunPass(ctx, func(ctx context.Context, pass *ReadPass) error {
		probeAddr, _ := core.ParseAddress(probeDeadAddress)
		if _, err := pass.Balance(ctx, probeAddr); err != nil {
			return err
		}
		res = ProbeResult{
			ChainID:             r.chainID,
			BlockNumber:         pass.Head.Number,
			BlockHash:           pass.Head.Hash.Hex(),
			BlockTimeUnix:       pass.Head.TimeUnix,
			EIP1898OK:           !pass.useNumberPin,
			LightClientFallback: pass.useNumberPin,
		}
		return nil
	})
	if err != nil {
		return ProbeResult{}, err
	}
	res.BlockNumber = head.Number
	res.BlockHash = head.Hash.Hex()
	res.BlockTimeUnix = head.TimeUnix
	return res, nil
}

// StartCheck verifies chain identity, latest header hash, head freshness,
// EIP-7910 fork config (on Sepolia when supported), and every listed ERC-20
// token contract in reg (non-empty code and exact decimals()). With
// SkipUndeployedTokens on chain 31337, a token with no code is skipped and
// listed by AbsentTokens instead.
func (r *Reader) StartCheck(ctx context.Context, reg registry.Registry) (Head, error) {
	if r == nil || r.caller == nil {
		return Head{}, rpc.ErrEndpoint
	}
	if reg.ChainID != r.chainID {
		return Head{}, fmt.Errorf("%w: registry chain %d != reader chain %d", ErrWrongChain, uint64(reg.ChainID), uint64(r.chainID))
	}
	skip := r.opts.SkipUndeployedTokens && r.chainID == core.Anvil
	var absent []registry.Token
	head, err := r.RunPass(ctx, func(ctx context.Context, pass *ReadPass) error {
		absent = absent[:0]
		if err := pass.CheckForkConfig(ctx); err != nil {
			return err
		}
		for _, tok := range reg.Tokens() {
			if tok.IsNative() {
				continue
			}
			if skip {
				code, err := pass.Code(ctx, tok.Address)
				if err != nil {
					return err
				}
				if len(code) == 0 {
					absent = append(absent, tok)
					continue
				}
			}
			if err := pass.VerifyToken(ctx, reg, tok); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Head{}, err
	}
	r.absentMu.Lock()
	r.absent = absent
	r.absentMu.Unlock()
	return head, nil
}

// AbsentTokens lists the tokens that the last successful StartCheck skipped
// because their address holds no code. It is empty on every chain but 31337.
func (r *Reader) AbsentTokens() []registry.Token {
	r.absentMu.Lock()
	defer r.absentMu.Unlock()
	return append([]registry.Token(nil), r.absent...)
}

// ReadPass holds one pinned block snapshot for consistent multi-call reads.
type ReadPass struct {
	reader       *Reader
	caller       Caller
	chainID      core.ChainID
	Head         Head
	atHex        string
	lightClient  bool
	useNumberPin bool
}

// BeginPass checks eth_chainId, verifies the latest block header hash locally,
// checks MaxHeadLag, and returns a ReadPass pinned to that canonical head.
func (r *Reader) BeginPass(ctx context.Context) (*ReadPass, error) {
	if r == nil || r.caller == nil {
		return nil, rpc.ErrEndpoint
	}
	if err := r.chainID.Validate(); err != nil {
		return nil, err
	}
	results, err := callBatch(ctx, r.caller, []rpc.BatchCall{
		{Method: "eth_chainId"},
		{Method: "eth_getBlockByNumber", Args: []any{"latest", false}},
	})
	if err != nil {
		return nil, err
	}
	if results[0].Err != nil {
		return nil, results[0].Err
	}
	if err := verifyChainIDRaw(results[0].Result, r.chainID); err != nil {
		return nil, err
	}
	if results[1].Err != nil {
		return nil, results[1].Err
	}
	head, err := VerifyHeaderJSON(results[1].Result)
	if err != nil {
		return nil, err
	}
	if err := CheckHeadLag(head, r.opts.Clock(), r.opts.MaxHeadLag); err != nil {
		return nil, err
	}
	return &ReadPass{
		reader:       r,
		caller:       r.caller,
		chainID:      r.chainID,
		Head:         head,
		atHex:        hexutil.EncodeUint64(head.Number),
		lightClient:  r.opts.LightClient,
		useNumberPin: r.useNumberPin.Load(),
	}, nil
}

// RunPass executes fn inside a pinned ReadPass and verifies at End that the
// pinned block remained canonical. If a reorg is detected, RunPass retries
// once on a fresh head and fails with ErrReorg if the second pass also reorgs.
func (r *Reader) RunPass(ctx context.Context, fn func(context.Context, *ReadPass) error) (Head, error) {
	for attempt := 0; attempt < maxReorgAttempts; attempt++ {
		pass, err := r.BeginPass(ctx)
		if err != nil {
			return Head{}, err
		}
		readErr := fn(ctx, pass)
		if readErr != nil {
			if errors.Is(readErr, ErrReorg) && attempt+1 < maxReorgAttempts {
				continue
			}
			// Check whether the pinned block reorged underneath a failed read.
			if endErr := pass.End(ctx); errors.Is(endErr, ErrReorg) && attempt+1 < maxReorgAttempts {
				continue
			}
			return Head{}, readErr
		}
		endErr := pass.End(ctx)
		if errors.Is(endErr, ErrReorg) {
			if attempt+1 < maxReorgAttempts {
				continue
			}
			return Head{}, ErrReorg
		}
		if endErr != nil {
			return Head{}, endErr
		}
		return pass.Head, nil
	}
	return Head{}, ErrReorg
}

// UseNumberPin reports whether this pass used the Helios block-number pin fallback.
func (p *ReadPass) UseNumberPin() bool { return p.useNumberPin }

// End re-fetches the pinned block by hex number, recomputes types.Header.Hash()
// locally, and fails with ErrReorg if the block vanished or its hash changed.
func (p *ReadPass) End(ctx context.Context) error {
	raw, err := p.caller.Call(ctx, "eth_getBlockByNumber", p.atHex, false)
	if err != nil {
		return err
	}
	_, head, err := decodeFullHeader(raw)
	if errors.Is(err, ErrNoBlock) {
		return fmt.Errorf("%w: block %d disappeared", ErrReorg, p.Head.Number)
	}
	if err != nil {
		return err
	}
	if head.Number != p.Head.Number || head.Hash != p.Head.Hash {
		return fmt.Errorf("%w: block %d hash changed", ErrReorg, p.Head.Number)
	}
	return nil
}

// Balance reads an account's native ETH balance pinned to this pass.
func (p *ReadPass) Balance(ctx context.Context, account core.Address) (core.Wei, error) {
	raw, err := p.callPinned(ctx, "eth_getBalance", account.LowerHex())
	if err != nil {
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

// Code reads an account's runtime bytecode pinned to this pass.
func (p *ReadPass) Code(ctx context.Context, account core.Address) ([]byte, error) {
	raw, err := p.callPinned(ctx, "eth_getCode", account.LowerHex())
	if err != nil {
		return nil, err
	}
	return parseHexBytes(raw)
}

// Storage reads one storage slot of an account pinned to this pass.
func (p *ReadPass) Storage(ctx context.Context, account core.Address, slot [32]byte) ([32]byte, error) {
	raw, err := p.callPinned(ctx, "eth_getStorageAt", account.LowerHex(), "0x"+hex.EncodeToString(slot[:]))
	if err != nil {
		return [32]byte{}, err
	}
	data, err := parseHexBytes(raw)
	if err != nil {
		return [32]byte{}, err
	}
	if len(data) != 32 {
		return [32]byte{}, ErrBadResponse
	}
	return [32]byte(data), nil
}

// Nonce reads an account's transaction count strictly at "latest" (never "pending").
func (p *ReadPass) Nonce(ctx context.Context, account core.Address) (uint64, error) {
	raw, err := p.caller.Call(ctx, "eth_getTransactionCount", account.LowerHex(), "latest")
	if err != nil {
		return 0, err
	}
	val, err := parseQuantity(raw, 64)
	if err != nil {
		return 0, err
	}
	return val.Uint64(), nil
}

// CallContract executes a read-only eth_call pinned to this pass.
func (p *ReadPass) CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error) {
	callObj := map[string]any{
		"to":   to.LowerHex(),
		"data": "0x" + hex.EncodeToString(data),
	}
	raw, err := p.callPinned(ctx, "eth_call", callObj)
	if err != nil {
		var rem *rpc.RemoteError
		if errors.As(err, &rem) && rem.Code == revertErrorCode {
			return nil, fmt.Errorf("%w: %w", ErrReverted, err)
		}
		return nil, err
	}
	return parseHexBytes(raw)
}

// VerifyToken verifies that token is in reg, has non-empty bytecode on-chain,
// and returns the exact registered decimals() uint256 word.
func (p *ReadPass) VerifyToken(ctx context.Context, reg registry.Registry, token registry.Token) error {
	listed, ok := reg.BySymbol(token.Symbol)
	if !ok || listed != token || token.IsNative() {
		return ErrToken
	}
	code, err := p.Code(ctx, token.Address)
	if err != nil {
		return err
	}
	if len(code) == 0 {
		return fmt.Errorf("%w: %s has no code", ErrToken, token.Symbol)
	}
	out, err := p.CallContract(ctx, token.Address, []byte{0x31, 0x3c, 0xe5, 0x67}) // decimals()
	if err != nil {
		return fmt.Errorf("%w: %s decimals() failed: %w", ErrToken, token.Symbol, err)
	}
	val, err := parseUint256Word(out)
	if err != nil || !val.IsUint64() || val.Uint64() != uint64(token.Decimals) {
		return fmt.Errorf("%w: %s decimals mismatch", ErrToken, token.Symbol)
	}
	return nil
}

// TokenBalance reads ERC-20 balanceOf(owner) for a listed registry token pinned to this pass.
func (p *ReadPass) TokenBalance(ctx context.Context, reg registry.Registry, token registry.Token, owner core.Address) (core.Units, error) {
	listed, ok := reg.BySymbol(token.Symbol)
	if !ok || listed != token || token.IsNative() {
		return core.Units{}, ErrToken
	}
	var calldata [36]byte
	// balanceOf(address) = 0x70a08231
	calldata[0], calldata[1], calldata[2], calldata[3] = 0x70, 0xa0, 0x82, 0x31
	copy(calldata[16:36], owner[:])

	out, err := p.CallContract(ctx, token.Address, calldata[:])
	if err != nil {
		return core.Units{}, err
	}
	val, err := parseUint256Word(out)
	if err != nil {
		return core.Units{}, err
	}
	return core.UnitsFromBigInt(val)
}

// CheckForkConfig verifies the node's EIP-7910 eth_config fork ID against the
// locally computed Sepolia fork ID at the pinned head. When eth_config is not
// implemented by the node (-32601) or the chain is Anvil, CheckForkConfig succeeds.
func (p *ReadPass) CheckForkConfig(ctx context.Context) error {
	if p.chainID != core.Sepolia {
		return nil
	}
	results, err := callBatch(ctx, p.caller, []rpc.BatchCall{
		{Method: "eth_config"},
		{Method: "eth_getBlockByNumber", Args: []any{"0x0", false}},
	})
	if err != nil {
		return err
	}
	if results[0].Err != nil {
		var rem *rpc.RemoteError
		if errors.As(results[0].Err, &rem) && rem.Code == methodNotFoundErrorCode {
			return nil
		}
		return results[0].Err
	}
	if results[1].Err != nil {
		return results[1].Err
	}
	genHeader, genHead, err := decodeFullHeader(results[1].Result)
	if err != nil {
		return err
	}
	if genHead.Hash != SepoliaGenesisHash {
		return fmt.Errorf("%w: block 0 is not Sepolia genesis", ErrWrongChain)
	}

	var cfg struct {
		Current *struct {
			ForkID string `json:"forkId"`
		} `json:"current"`
	}
	if err := json.Unmarshal(results[0].Result, &cfg); err != nil || cfg.Current == nil {
		return ErrBadResponse
	}
	gotID, err := parseHexBytesRaw(cfg.Current.ForkID)
	if err != nil || len(gotID) != 4 {
		return ErrBadResponse
	}
	wantID := SepoliaForkID(genHeader.Time, p.Head.Number, p.Head.TimeUnix)
	if !bytes.Equal(gotID, wantID[:]) {
		return fmt.Errorf("%w: RPC reported 0x%x, expected 0x%x", ErrWrongFork, gotID, wantID)
	}
	return nil
}

func (p *ReadPass) blockParam() any {
	if p.useNumberPin {
		return p.atHex
	}
	return BlockHashParam{
		BlockHash:        p.Head.Hash.Hex(),
		RequireCanonical: true,
	}
}

// callPinned sends method with args and the pinned block as its last parameter.
func (p *ReadPass) callPinned(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	raw, err := p.caller.Call(ctx, method, append(args, p.blockParam())...)
	if err == nil {
		return raw, nil
	}
	var rem *rpc.RemoteError
	if errors.As(err, &rem) {
		switch rem.Code {
		case invalidParamsErrorCode:
			// ONLY Helios LightClient profile falls back on -32602 from EIP-1898 to pinned hex block number.
			if p.lightClient && !p.useNumberPin {
				p.useNumberPin = true
				if p.reader != nil {
					p.reader.useNumberPin.Store(true)
				}
				return p.caller.Call(ctx, method, append(args, p.atHex)...)
			}
			return nil, fmt.Errorf("%w: code %d", ErrEIP1898Unsupported, rem.Code)
		case methodNotFoundErrorCode, -32004:
			return nil, fmt.Errorf("%w: code %d", ErrEIP1898Unsupported, rem.Code)
		case -32000, -32001:
			if len(rem.RevertData()) > 0 {
				// Some nodes answer a reverted eth_call with -32000 and its revert data.
				return nil, fmt.Errorf("%w: %w", ErrReverted, err)
			}
			return nil, fmt.Errorf("%w: code %d", ErrReorg, rem.Code)
		}
	}
	return nil, err
}

func callBatch(ctx context.Context, caller Caller, calls []rpc.BatchCall) ([]rpc.BatchResult, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	if bc, ok := caller.(BatchCaller); ok && len(calls) > 1 {
		return bc.CallBatch(ctx, calls)
	}
	out := make([]rpc.BatchResult, len(calls))
	for i, cl := range calls {
		raw, err := caller.Call(ctx, cl.Method, cl.Args...)
		if err != nil {
			var rem *rpc.RemoteError
			if errors.As(err, &rem) {
				out[i] = rpc.BatchResult{Err: rem}
				continue
			}
			return nil, err
		}
		out[i] = rpc.BatchResult{Result: raw}
	}
	return out, nil
}

func parseHexBytes(raw json.RawMessage) ([]byte, error) {
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return nil, ErrBadResponse
	}
	return parseHexBytesRaw(encoded)
}

func parseHexBytesRaw(encoded string) ([]byte, error) {
	if !strings.HasPrefix(encoded, "0x") || len(encoded)%2 != 0 {
		return nil, ErrBadResponse
	}
	decoded, err := hex.DecodeString(encoded[2:])
	if err != nil {
		return nil, ErrBadResponse
	}
	return decoded, nil
}

func parseUint256Word(data []byte) (*big.Int, error) {
	if len(data) != 32 {
		return nil, ErrBadResponse
	}
	return new(big.Int).SetBytes(data), nil
}
