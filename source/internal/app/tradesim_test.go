package app

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/sim"
	"accesslayer/internal/core"
)

// With no local Anvil and RPC simulation off in Settings, a DeFi action stops before any
// unsigned transaction leaves the Mac (A-10). The Anvil caller simulates only at the pinned head.
func TestTradeSimClientHonoursTheFallbackSwitch(t *testing.T) {
	ctx := context.Background()
	_, _, err := (&API{}).tradeSimClient(ctx, &chainRuntime{}, read.Head{Number: 5})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "simulation_unavailable" {
		t.Fatalf("no simulator and fallback off: %v", err)
	}
	c := anvilSimCaller{head: read.Head{Number: 5}}
	if _, err := c.Call(ctx, "eth_simulateV1", map[string]any{}, "0x6"); !errors.Is(err, sim.ErrUnavailable) {
		t.Fatalf("simulation off the pinned block: %v", err)
	}
}

func TestSentAsReviewedChecksExpectedChainAndSigner(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	owner := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	target := core.Address{19: 0x42}
	to := common.BytesToAddress(target[:])
	data := []byte{0xde, 0xad, 0xbe, 0xef}
	sepoliaID := big.NewInt(int64(core.Sepolia))
	tx, err := types.SignNewTx(key, types.LatestSignerForChainID(sepoliaID), &types.DynamicFeeTx{
		ChainID: sepoliaID, Nonce: 1, GasTipCap: big.NewInt(1), GasFeeCap: big.NewInt(2),
		Gas: 21000, To: &to, Value: big.NewInt(0), Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sentAsReviewed(tx, core.Sepolia, owner, target, "0xdeadbeef") {
		t.Fatal("valid Sepolia tx was refused")
	}
	if sentAsReviewed(tx, core.Anvil, owner, target, "0xdeadbeef") {
		t.Fatal("Sepolia tx verified under Anvil chain ID")
	}
	if sentAsReviewed(tx, core.Sepolia, core.Address{19: 0x99}, target, "0xdeadbeef") {
		t.Fatal("tx verified for wrong owner")
	}
}

func TestIsAddressTopicRejectsShortAndDirtyPadding(t *testing.T) {
	good := "0x000000000000000000000000" + "1c7d4b196cb0c7b01d743fbc6116a902379c7238"
	dirty := "0x000000000000000000000001" + "1c7d4b196cb0c7b01d743fbc6116a902379c7238"
	if !isAddressTopic(good) {
		t.Fatal("canonical address topic refused")
	}
	if isAddressTopic("0x1234") || isAddressTopic(dirty) {
		t.Fatal("short or non-zero-padded topic accepted")
	}
}
