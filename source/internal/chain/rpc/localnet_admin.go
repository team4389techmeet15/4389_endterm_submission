package rpc

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strings"
	"sync/atomic"

	"golang.org/x/crypto/sha3"
)

// LocalnetAdmin provides the fixed Anvil writes for the bundled local test network.
type LocalnetAdmin struct {
	ep   Poster
	next atomic.Uint64
}

func NewLocalnetAdmin(ep Poster) *LocalnetAdmin {
	return &LocalnetAdmin{ep: ep}
}

var maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

const forkSessionPrefix = "http://127.0.0.1:42872/f/"

func (l *LocalnetAdmin) SetBalance(ctx context.Context, addr [20]byte, wei *big.Int) error {
	if !validLocalnetUnits(wei) {
		return ErrResponse
	}
	_, err := l.call(ctx, "anvil_setBalance", localnetHex(addr[:]), "0x"+wei.Text(16))
	return err
}

// ResetToFork accepts only a session from the app's loopback fork relay.
func (l *LocalnetAdmin) ResetToFork(ctx context.Context, sessionURL string, block uint64) error {
	token, ok := strings.CutPrefix(sessionURL, forkSessionPrefix)
	if !ok || len(token) != 32 || block == 0 || token != strings.ToLower(token) {
		return ErrResponse
	}
	if _, err := hex.DecodeString(token); err != nil {
		return ErrResponse
	}
	_, err := l.call(ctx, "anvil_reset", map[string]any{"forking": map[string]any{
		"jsonRpcUrl": sessionURL, "blockNumber": block,
	}})
	return err
}

// Anvil derives these public addresses from its default test mnemonic.
var defaultAnvilAddresses = [...]string{
	"f39fd6e51aad88f6f4ce6ab8827279cfffb92266",
	"70997970c51812dc3a010c7d01b50e0d17dc79c8",
	"3c44cdddb6a900fa2b585dd299e03d12fa4293bc",
	"90f79bf6eb2c4f870365e785982e1f101e93b906",
	"15d34aaf54267db7d7c367839aaf71a00a2c6a65",
	"9965507d1a55bcc2695c58ba16fb37d819b0a4dc",
	"976ea74026e726554db657fa54763abd0c3a0aa9",
	"14dc79964da2c08b23698b3d3cc7ca32193d9955",
	"23618e81e3f5cdf7f54c3d65f7fbc0abf5b21e8f",
	"a0ee7a142d267c1f36714e4a8f75612f20a79720",
}

func (l *LocalnetAdmin) ClearCode(ctx context.Context, addr [20]byte) error {
	target := hex.EncodeToString(addr[:])
	for _, allowed := range defaultAnvilAddresses {
		if target == allowed {
			_, err := l.call(ctx, "anvil_setCode", "0x"+target, "0x")
			return err
		}
	}
	return ErrResponse
}

func (l *LocalnetAdmin) ClearDefaultAccountCode(ctx context.Context) error {
	for _, target := range defaultAnvilAddresses {
		if _, err := l.call(ctx, "anvil_setCode", "0x"+target, "0x"); err != nil {
			return err
		}
	}
	return nil
}

// SetTokenBalance updates the balance mapping at the slot recorded in the token registry.
func (l *LocalnetAdmin) SetTokenBalance(ctx context.Context, token, holder [20]byte, slot uint64, units *big.Int) error {
	if token == ([20]byte{}) || !validLocalnetUnits(units) {
		return ErrResponse
	}
	var words [64]byte
	copy(words[12:32], holder[:])
	binary.BigEndian.PutUint64(words[56:], slot)
	hasher := sha3.NewLegacyKeccak256()
	_, _ = hasher.Write(words[:])
	var value [32]byte
	units.FillBytes(value[:])
	_, err := l.call(ctx, "anvil_setStorageAt", localnetHex(token[:]), localnetHex(hasher.Sum(nil)), localnetHex(value[:]))
	return err
}

func (l *LocalnetAdmin) DumpState(ctx context.Context) (string, error) {
	raw, err := l.call(ctx, "anvil_dumpState")
	if err != nil {
		return "", err
	}
	var state string
	if json.Unmarshal(raw, &state) != nil || !validLocalnetState(state) {
		return "", ErrResponse
	}
	return state, nil
}

func (l *LocalnetAdmin) LoadState(ctx context.Context, state string) error {
	if !validLocalnetState(state) {
		return ErrResponse
	}
	raw, err := l.call(ctx, "anvil_loadState", state)
	if err != nil {
		return err
	}
	var ok bool
	if json.Unmarshal(raw, &ok) != nil || !ok {
		return ErrResponse
	}
	return nil
}

func validLocalnetState(value string) bool {
	return strings.HasPrefix(value, "0x") && len(value) > 2 && len(value)%2 == 0
}

func validLocalnetUnits(n *big.Int) bool {
	return n != nil && n.Sign() >= 0 && n.Cmp(maxUint256) <= 0
}

func localnetHex(b []byte) string { return "0x" + hex.EncodeToString(b) }

func (l *LocalnetAdmin) call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	if l == nil || l.ep == nil {
		return nil, ErrEndpoint
	}
	if args == nil {
		args = []any{}
	}
	id := l.next.Add(1)
	body, err := json.Marshal(jsonRPCRequest{JSONRPC: "2.0", ID: id, Method: method, Params: args})
	if err != nil {
		return nil, ErrResponse
	}
	resp, err := l.ep.PostJSON(ctx, body)
	if err != nil {
		return nil, mapTransportError(err)
	}
	if resp == nil {
		return nil, ErrUnavailable
	}
	if resp.StatusCode != 200 {
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode}
	}
	if len(resp.Body) > maxResponseBytes {
		return nil, ErrResponse
	}
	return decodeResponse(resp.Body, id)
}
