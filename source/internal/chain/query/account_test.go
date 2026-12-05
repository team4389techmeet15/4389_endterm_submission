package query

import (
	"context"
	"encoding/json"
	"math/big"
	"slices"
	"testing"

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

// delegationReader is a reader whose node answers eth_getCode with code.
func delegationReader(t *testing.T, code []byte) *read.Reader {
	t.Helper()
	head, _ := makeBlockJSON(t, 5, nil)
	m := &mockRPC{fn: func(method string, args ...any) (json.RawMessage, error) {
		switch method {
		case "eth_chainId":
			return json.RawMessage(`"0x7a69"`), nil
		case "eth_getBlockByNumber":
			return head, nil
		case "eth_getCode":
			return json.Marshal(hexutil.Encode(code))
		}
		t.Errorf("unexpected method %s", method)
		return nil, nil
	}}
	reader, err := read.NewReader(m, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func TestDelegationReadsDesignator(t *testing.T) {
	delegate := core.Address{0x63, 0xc0, 19: 0x01}
	designator := append([]byte{0xef, 0x01, 0x00}, delegate[:]...)
	for name, tc := range map[string]struct {
		code []byte
		ok   bool
	}{
		"designator":      {designator, true},
		"no code":         {nil, false},
		"contract":        {[]byte{0x60, 0x80, 0x60, 0x40}, false},
		"short":           {designator[:22], false},
		"long":            {append(designator, 0x00), false},
		"other prefix":    {append([]byte{0xef, 0x01, 0x01}, delegate[:]...), false},
		"zero delegate":   {append([]byte{0xef, 0x01, 0x00}, make([]byte, 20)...), false},
		"legacy ef00 tag": {append([]byte{0xef, 0x00, 0x00}, delegate[:]...), false},
	} {
		var got core.Address
		var ok bool
		_, err := delegationReader(t, tc.code).RunPass(t.Context(), func(ctx context.Context, pass *read.ReadPass) error {
			var err error
			got, ok, err = Delegation(ctx, pass, core.Address{0x32})
			return err
		})
		if err != nil || ok != tc.ok || (ok && got != delegate) || (!ok && !got.IsZero()) {
			t.Errorf("%s: delegate %s, ok %v, err %v", name, got, ok, err)
		}
	}
}

func TestZeroValueIncomingFlagged(t *testing.T) {
	user, peer := core.Address{0x32}, core.Address{0x77}
	result := Result{Kind: KindActivity, Transactions: []Transaction{
		{Hash: "0x01", From: peer, To: user, Asset: "USDC", Units: core.UnitsFromUint64(0)},
		{Hash: "0x02", From: peer, To: user, Asset: "USDC", Units: core.UnitsFromUint64(5)},
		{Hash: "0x03", From: user, To: peer, Asset: "ETH", Units: core.UnitsFromUint64(0)},
		{Hash: "0x04", From: user, To: peer, Asset: "DAI", Units: core.UnitsFromUint64(0)},
	}}
	FlagActivity(&result)
	want := [][]string{{FlagZeroValue}, nil, nil, {FlagZeroValue}}
	for i, tx := range result.Transactions {
		if !slices.Equal(tx.Flags, want[i]) {
			t.Errorf("%s flags = %v, want %v", tx.Hash, tx.Flags, want[i])
		}
	}
	// Flagging twice adds nothing.
	FlagActivity(&result)
	if len(result.Transactions[0].Flags) != 1 {
		t.Fatalf("flags after a second pass = %v", result.Transactions[0].Flags)
	}
}

func TestActivityFlagsZeroValueTransfer(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	accountKey, peerKey := fixtureKey(t, "account"), fixtureKey(t, "peer")
	account := core.Address(crypto.PubkeyToAddress(accountKey.PublicKey))
	one, err := build.ERC20(core.Anvil, core.Address(crypto.PubkeyToAddress(peerKey.PublicKey)), usdc.Address, account, core.UnitsFromUint64(1))
	if err != nil {
		t.Fatal(err)
	}
	// build.ERC20 refuses a zero amount, so the poisoning transfer is written by hand:
	// transfer(account, 0).
	zero := append([]byte{0xa9, 0x05, 0x9c, 0xbb}, common.LeftPadBytes(account[:], 32)...)
	zero = append(zero, make([]byte, 32)...)
	poison := signTx(t, peerKey, 31337, 1, common.Address(usdc.Address), big.NewInt(0), zero)
	real := signTx(t, peerKey, 31337, 2, common.Address(usdc.Address), big.NewInt(0), one.Data)
	head, _ := makeBlockJSON(t, 1, []*types.Transaction{poison, real}, common.Hash{1})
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
	result, err := (&Service{Reader: reader, RPC: m, Registry: reg}).Execute(context.Background(), Request{Kind: KindActivity, Account: account})
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string][]string{}
	for _, tx := range result.Transactions {
		flags[tx.Hash] = tx.Flags
	}
	if len(result.Transactions) != 2 || !slices.Equal(flags[poison.Hash().Hex()], []string{FlagZeroValue}) || flags[real.Hash().Hex()] != nil {
		t.Fatalf("activity = %+v", result.Transactions)
	}
}
