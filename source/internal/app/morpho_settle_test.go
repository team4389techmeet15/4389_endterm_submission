package app

import (
	"math/big"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

// A wallet that wraps the reviewed call (MetaMask's Delegation Framework) still settles
// when the target's own event names the wallet; another contract's event or another
// account does not count.
func TestMorphoReceiptNamesOwner(t *testing.T) {
	owner := core.Address{19: 0xe4}
	vault := common.HexToAddress("0x8077608b08aC9073D935b858F12d343e3540bE23")
	withdraw := common.HexToHash("0xfbde797d201c681b91056529119e0b02407c7bb96a4a2c75c01fc9667232c8db")
	ownerTopic := common.BytesToHash(owner[:])
	logs := []*types.Log{{Address: vault, Topics: []common.Hash{withdraw, ownerTopic, ownerTopic, ownerTopic}}}
	if !morphoReceiptNamesOwner(logs, vault.Hex(), owner) {
		t.Fatal("the vault's Withdraw for the wallet was not accepted")
	}
	if morphoReceiptNamesOwner(logs, "0xd011EE229E7459ba1ddd22631eF7bF528d424A14", owner) {
		t.Fatal("an event of another contract was accepted")
	}
	if morphoReceiptNamesOwner(logs, vault.Hex(), core.Address{19: 0x01}) {
		t.Fatal("an event naming another account was accepted")
	}
}

// A rename sent through a wallet wrapper still settles when the vault's SetName or
// SetSymbol event carries the exact string the reviewed call encoded. The real
// transaction 0xcdd44607… on Sepolia of 2026-11-29 wrapped setName in MetaMask's
// Delegation Framework, and the vault's event carried only the new name.
func TestMorphoReceiptSetsName(t *testing.T) {
	vault := common.HexToAddress("0x71c31bEdb4094Ef690e509f72BeBf46B28237726")
	name, err := morpho.SetName("fcbsmallleagueteamornot")
	if err != nil {
		t.Fatal(err)
	}
	calldata := hexutil.Encode(name)
	data := stringEventData("fcbsmallleagueteamornot")
	logs := []*types.Log{{Address: vault, Topics: []common.Hash{morpho.TopicSetName}, Data: data}}

	if !morphoReceiptSetsName(logs, vault.Hex(), calldata) {
		t.Fatal("the vault's SetName for the reviewed string was not accepted")
	}
	if morphoReceiptSetsName(logs, "0xd011EE229E7459ba1ddd22631eF7bF528d424A14", calldata) {
		t.Fatal("an event of another contract was accepted")
	}
	other, _ := morpho.SetName("another-name")
	if morphoReceiptSetsName(logs, vault.Hex(), hexutil.Encode(other)) {
		t.Fatal("a different reviewed string was accepted")
	}
	wrongTopic := []*types.Log{{Address: vault, Topics: []common.Hash{morpho.TopicSetSymbol}, Data: data}}
	if morphoReceiptSetsName(wrongTopic, vault.Hex(), calldata) {
		t.Fatal("a symbol event was accepted as a name")
	}
	symbol, _ := morpho.SetSymbol("mvUSDC")
	symbolData := stringEventData("mvUSDC")
	symbolLogs := []*types.Log{{Address: vault, Topics: []common.Hash{morpho.TopicSetSymbol}, Data: symbolData}}
	if !morphoReceiptSetsName(symbolLogs, vault.Hex(), hexutil.Encode(symbol)) {
		t.Fatal("the vault's SetSymbol for the reviewed string was not accepted")
	}
}

// stringEventData is the ABI data of one string in an event or return value.
func stringEventData(s string) []byte {
	out := make([]byte, 64+len(s))
	new(big.Int).SetInt64(32).FillBytes(out[:32])
	new(big.Int).SetInt64(int64(len(s))).FillBytes(out[32:64])
	copy(out[64:], s)
	return out
}

// Ethereum Sepolia reads every missed block; only a fast chain restarts near its head.
func TestActivitySkipsOnlyOffSepolia(t *testing.T) {
	if _, skip := activitySkip(uint64(core.Sepolia), 20_000, 100); skip {
		t.Fatal("Sepolia skipped missed blocks")
	}
	if next, skip := activitySkip(421614, 20_000, 100); !skip || next != 20_000-watchTxBackfill {
		t.Fatalf("Arbitrum: %d %v", next, skip)
	}
	if _, skip := activitySkip(421614, 20_000, 19_000); skip {
		t.Fatal("a cursor within the lag skipped")
	}
}

// On Arbitrum Sepolia the watcher knows Circle's USDC, so a token named USDC at another
// address is a fake there too.
func TestArbitrumKnowsGenuineUSDC(t *testing.T) {
	addr, sym, ok := watchTokenBySymbol(421614, "USDC")
	if want, _ := destinationUSDC(421614); !ok || sym != "USDC" || addr != want || want.IsZero() {
		t.Fatalf("Arbitrum USDC: %s %s %v", addr.Checksum(), sym, ok)
	}
}

// An order's budget is its amount for each fill left.
func TestOrderBudget(t *testing.T) {
	if b, ok := orderBudget(store.TradeOrder{AmountIn: "5000000", FillsTotal: 4, FillsDone: 1}); !ok || b.String() != "15000000" {
		t.Fatalf("DCA: %v %v", b, ok)
	}
	if b, ok := orderBudget(store.TradeOrder{AmountIn: "7"}); !ok || b.String() != "7" {
		t.Fatalf("limit: %v %v", b, ok)
	}
	if _, ok := orderBudget(store.TradeOrder{AmountIn: "7", FillsTotal: 2, FillsDone: 2}); ok {
		t.Fatal("a finished DCA had a budget")
	}
}

// A budget approval's wallet answer is recorded once; any other operation falls through
// to the payment path.
func TestBudgetApprovalResultIsRecorded(t *testing.T) {
	h := newTestHarness(t)
	budgetOperations.Store("op-budget", "ord-1")
	if !recordBudgetResult(h.api, walletbridge.Result{OperationID: "op-budget", Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK}) {
		t.Fatal("the budget approval's result was not recorded")
	}
	if recordBudgetResult(h.api, walletbridge.Result{OperationID: "op-budget"}) {
		t.Fatal("the same result was recorded twice")
	}
	if recordBudgetResult(h.api, walletbridge.Result{OperationID: "op-payment"}) {
		t.Fatal("a payment's result was taken as a budget approval")
	}
}
