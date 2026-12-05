package app

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"accesslayer/internal/cctp"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/staking"
	"accesslayer/internal/store"
	"accesslayer/internal/xchain"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// fakeReceiptChain answers the three reads of a reconcile: the receipt, its block header
// and the transaction.
type fakeReceiptChain map[string]json.RawMessage

func (f fakeReceiptChain) Call(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
	if raw, ok := f[method]; ok {
		return raw, nil
	}
	return nil, fmt.Errorf("unexpected %s", method)
}

func (f fakeReceiptChain) CallBatch(context.Context, []rpc.BatchCall) ([]rpc.BatchResult, error) {
	return nil, fmt.Errorf("unexpected batch")
}

// bundledReceipt is a batch that a bundler key (not the owner) sent to an account contract,
// as an ERC-4337 smart account's batch reaches the chain, with logs as its receipt.
func bundledReceipt(t *testing.T, logs []*types.Log) fakeReceiptChain {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	entryPoint := common.HexToAddress("0x0000000071727De22E5E9d8BAf0edAc6f37da032")
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(int64(core.Sepolia))), &types.DynamicFeeTx{
		ChainID: big.NewInt(int64(core.Sepolia)), To: &entryPoint, Gas: 300000, GasFeeCap: big.NewInt(2e9), GasTipCap: big.NewInt(1e9), Data: []byte{1, 2, 3, 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	header := &types.Header{Number: big.NewInt(100), Difficulty: new(big.Int), BaseFee: big.NewInt(1e9)}
	for _, l := range logs {
		l.TxHash, l.BlockHash, l.BlockNumber = tx.Hash(), header.Hash(), 100
	}
	receipt := &types.Receipt{Type: types.DynamicFeeTxType, Status: 1, TxHash: tx.Hash(), BlockHash: header.Hash(), BlockNumber: big.NewInt(100), Logs: logs, Bloom: types.CreateBloom(&types.Receipt{Logs: logs})}
	enc := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	return fakeReceiptChain{"eth_getTransactionReceipt": enc(receipt), "eth_getBlockByNumber": enc(header), "eth_getTransactionByHash": enc(tx)}
}

func TestStakingBatchFromABundlerSettlesByTheOwnersEvents(t *testing.T) {
	h := newTestHarness(t)
	owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	l, err := staking.Sepolia(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	amount := big.NewInt(1000)
	approval := &types.Log{Address: common.Address(l.StETH), Data: common.LeftPadBytes(amount.Bytes(), 32),
		Topics: []common.Hash{crypto.Keccak256Hash([]byte("Approval(address,address,uint256)")), common.Hash(addrTopic(owner)), common.Hash(addrTopic(l.WstETH))}}
	mint := &types.Log{Address: common.Address(l.WstETH), Data: common.LeftPadBytes(big.NewInt(900).Bytes(), 32),
		Topics: []common.Hash{common.Hash(staking.TopicTransfer), {}, common.Hash(addrTopic(owner))}}

	cases := []struct {
		name, action string
		logs         []*types.Log
		want         string
	}{
		{"wrap batch with the owner's approval and mint", staking.ActionWrap, []*types.Log{approval, mint}, "confirmed"},
		{"wrap batch without the approval", staking.ActionWrap, []*types.Log{mint}, "receipt_mismatch"},
		// Only a wrap can come as a batch: another action from another sender is refused.
		{"approve from another sender", staking.ActionApprove, []*types.Log{approval}, "transaction_mismatch"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			chain := bundledReceipt(t, c.logs)
			var rc types.Receipt
			_ = json.Unmarshal(chain["eth_getTransactionReceipt"], &rc)
			rt := &chainRuntime{rpc: chain, profile: store.RPCProfile{ChainID: core.Sepolia}}
			got, err := h.api.reconcileStaking(context.Background(), rt, owner,
				store.StakingActivity{Operation: "op", Action: c.action, Amount: amount.String(), Status: "submitted", Hash: rc.TxHash.Hex()}, 102)
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestCircleBatchFromABundlerSettlesByTheOwnersTransferToTheMessenger(t *testing.T) {
	h := newTestHarness(t)
	owner, _ := core.ParseAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	amount, maxFee := big.NewInt(1_000_000), big.NewInt(10_000)
	burn, err := cctp.BuildBurn(core.Sepolia, cctp.Burn{Amount: amount, DestinationDomain: cctp.BaseDomain, Owner: owner, MaxFee: maxFee, Finality: cctp.FastFinality})
	if err != nil {
		t.Fatal(err)
	}
	transferTopic := crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	messengerLog := &types.Log{Address: common.Address(cctp.Messenger), Topics: []common.Hash{{1}}}
	transferTo := func(to core.Address) *types.Log {
		return &types.Log{Address: common.Address(cctp.USDC), Data: common.LeftPadBytes(amount.Bytes(), 32),
			Topics: []common.Hash{transferTopic, common.Hash(addrTopic(owner)), common.Hash(addrTopic(to))}}
	}
	elsewhere, _ := core.ParseAddress("0x1111111111111111111111111111111111111111")
	for _, c := range []struct {
		name string
		logs []*types.Log
		want string
	}{
		{"the owner's USDC goes to the messenger", []*types.Log{transferTo(cctp.Messenger), messengerLog}, "sent"},
		// Someone else's burn in the same bundle and an unrelated transfer by the owner.
		{"the owner's USDC goes elsewhere", []*types.Log{transferTo(elsewhere), messengerLog}, "receipt_mismatch"},
	} {
		t.Run(c.name, func(t *testing.T) {
			chain := bundledReceipt(t, c.logs)
			var rc types.Receipt
			_ = json.Unmarshal(chain["eth_getTransactionReceipt"], &rc)
			rt := &chainRuntime{rpc: chain, profile: store.RPCProfile{ChainID: core.Sepolia}}
			got, _, err := h.api.reconcileBridge(context.Background(), rt, owner, store.BridgeTransfer{
				Operation: "op", DestChain: xchain.BaseSepolia, Amount: amount.String(), MinReceive: new(big.Int).Sub(amount, maxFee).String(),
				Asset: "USDC", Status: "submitted", Hash: rc.TxHash.Hex(), Calldata: hexutil.Encode(burn.Data), Value: "0",
			}, 102)
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}
