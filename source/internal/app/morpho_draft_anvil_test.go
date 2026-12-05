package app

import (
	"encoding/binary"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common/hexutil"
)

// TestMorphoDraftUsesLocalSimulation runs the real reader and Anvil simulator against
// synthetic contract state on a local node. The fixture wallet sends the approved call.
func TestMorphoDraftUsesLocalSimulation(t *testing.T) {
	url := startAnvil(t, "--chain-id", "11155111")
	owner, err := core.ParseAddress(anvilAccount0)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := morpho.VaultByKey("test-usdc")
	if !ok {
		t.Fatal("fixture vault is missing")
	}
	mustAnvil(t, url, "anvil_setCode", v.Asset.Address.Checksum(), morphoFixtureToken())
	mustAnvil(t, url, "anvil_setCode", v.Address.Checksum(), morphoFixtureVault(v.Asset.Address))
	mustAnvil(t, url, "anvil_setCode", morpho.VaultV1Factory.Checksum(), constantRuntime([32]byte{31: 1}))
	mustAnvil(t, url, "anvil_setStorageAt", v.Address.Checksum(), "0x"+hexWord(nil), "0x"+hexWord(big.NewInt(3_000_000)))
	mustAnvil(t, url, "evm_mine")
	h := newTestHarness(t)
	h.nowMu.Lock()
	h.now = time.Now()
	h.nowMu.Unlock()
	setupMorphoForkDrafts(t, h, url, owner)
	bridge := &openingBridge{}
	h.api.actionBridge = bridge
	conv := newConversation(t, h)

	p := draftMorphoWithdrawal(t, h, conv)
	if len(p.Call.Receives) != 1 || p.Call.Receives[0] != "1 USDC" || len(bridge.ops) != 0 {
		t.Fatalf("Morpho local simulation: %+v, %d wallet operations", p.Call, len(bridge.ops))
	}
	h.prompter.confirmAllow = true
	op, err := h.api.ApproveDraft(t.Context(), ApproveDraftRequest{ID: p.ID})
	if err != nil || len(bridge.ops) != 1 || len(bridge.signs) != 1 {
		t.Fatalf("Morpho local simulation approval: %v, %d wallet operations", err, len(bridge.ops))
	}
	sign := bridge.signs[0]
	hash := sendAs(t, url, map[string]string{"from": sign.From, "to": sign.To, "data": hexutil.Encode(sign.Data)})
	handled, err := RecordWalletAction(t.Context(), h.api, walletbridge.Result{
		Kind: walletbridge.KindSignTx, Status: walletbridge.StatusOK, OperationID: op.Operation.OperationID,
		SignTx: &walletbridge.SignTxResult{TxHash: hash, From: owner, ChainID: core.Sepolia},
	})
	if err != nil || !handled {
		t.Fatalf("Morpho local wallet result: %t, %v", handled, err)
	}
	waitLong(t, "the approved Morpho withdrawal to credit the wallet", url, 8*time.Second, func() bool {
		var balance hexutil.Bytes
		raw := mustAnvil(t, url, "eth_call", map[string]string{
			"to": v.Asset.Address.Checksum(), "data": hexutil.Encode(morpho.Call(morpho.SelBalanceOf, morpho.AddrWord(owner))),
		}, "latest")
		return json.Unmarshal(raw, &balance) == nil && new(big.Int).SetBytes(balance).Uint64() == 1_000_000
	})
}

// The token fixture tracks a single wallet balance in storage slot zero.
func morphoFixtureToken() string {
	a := newEVMAsm()
	a.selector()
	a.onSelector(binary.BigEndian.Uint32(morpho.SelBalanceOf), "balance")
	a.onSelector(binary.BigEndian.Uint32(morpho.SelAllowance), "allowance")
	a.onSelector(0x12345678, "credit")
	a.revert()
	a.label("balance")
	a.push(0)
	a.op(0x54) // SLOAD
	a.returnTop()
	a.label("allowance")
	a.push(0)
	a.returnTop()
	a.label("credit")
	a.push(4)
	a.op(0x35)
	a.push(0)
	a.op(0x54, 0x01) // Add the argument to the balance.
	a.push(0)
	a.op(0x55, 0x00) // SSTORE, STOP
	return a.hex()
}

func morphoFixtureVault(token core.Address) string {
	a := newEVMAsm()
	a.selector()
	a.onSelector(binary.BigEndian.Uint32(morpho.SelBalanceOf), "shares")
	a.onSelector(binary.BigEndian.Uint32(morpho.SelMaxWithdraw), "shares")
	a.onSelector(binary.BigEndian.Uint32(morpho.SelAsset), "asset")
	a.onSelector(binary.BigEndian.Uint32(morpho.SelMorpho), "blue")
	a.onSelector(0xb460af94, "withdraw")
	a.revert()
	a.label("shares")
	a.push(0)
	a.op(0x54)
	a.returnTop()
	a.label("asset")
	a.push(token[:]...)
	a.returnTop()
	a.label("blue")
	a.push(morpho.Blue[:]...)
	a.returnTop()
	a.label("withdraw")
	a.push(4)
	a.op(0x35)
	a.push(0)
	a.op(0x54, 0x03) // Subtract the withdrawal from the shares.
	a.push(0)
	a.op(0x55)
	a.push(0x12, 0x34, 0x56, 0x78)
	a.push(0xe0)
	a.op(0x1b)
	a.push(0)
	a.op(0x52)
	a.push(4)
	a.op(0x35)
	a.push(4)
	a.op(0x52) // credit(amount)
	a.push(0)
	a.push(0)
	a.push(36)
	a.push(0)
	a.push(0)
	a.push(token[:]...)
	a.op(0x5a, 0xf1, 0x61) // GAS, CALL, PUSH2 <credit_ok>
	a.fixups[len(a.code)] = "credit_ok"
	a.op(0, 0, 0x57)
	a.revert()
	a.label("credit_ok")
	a.push(1)
	a.returnTop()
	return a.hex()
}
