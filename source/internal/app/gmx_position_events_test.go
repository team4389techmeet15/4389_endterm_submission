package app

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/gmx"
)

type gmxFixtureLog struct {
	gmxEventLog
	BlockNumber string `json:"blockNumber"`
	TxHash      string `json:"transactionHash"`
}

func loadGMXDecreaseFixture(t *testing.T) []gmxFixtureLog {
	t.Helper()
	raw, err := os.ReadFile("testdata/gmx_position_decrease.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Logs []gmxFixtureLog }
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Logs) == 0 {
		t.Fatalf("fixture: %v", err)
	}
	return f.Logs
}

// Real PositionDecrease logs of the pinned EventEmitter decode to the wallet's ETH market
// positions, with an order type that is not a liquidation (the wallet closed them itself).
func TestDecodeGMXPositionDecreaseFromRealLogs(t *testing.T) {
	account, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	for _, l := range loadGMXDecreaseFixture(t) {
		block, _ := strconv.ParseUint(strings.TrimPrefix(l.BlockNumber, "0x"), 16, 64)
		d, ok := decodeGMXPositionDecrease(l.gmxEventLog, account, block, l.TxHash)
		if !ok {
			t.Fatalf("log in block %d did not decode", block)
		}
		if d.Market != gmx.ETHMarket || d.CollateralToken != gmx.WETH || d.Liquidation() || d.OrderType < 4 || d.OrderType > 6 || d.SizeAfterUSD == nil {
			t.Fatalf("block %d decoded %+v", block, d)
		}
		t.Logf("block %d: long %t, order type %d, size after %s", block, d.Long, d.OrderType, d.SizeAfterUSD)
	}
}

// A log for another account, another event, or a liquidation is told apart.
func TestDecodeGMXPositionDecreaseRefusesOtherLogs(t *testing.T) {
	account, _ := core.ParseAddress("0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4")
	l := loadGMXDecreaseFixture(t)[0].gmxEventLog
	other, _ := core.ParseAddress("0x00000000000000000000000000000000000000aa")
	if _, ok := decodeGMXPositionDecrease(l, other, 1, "0x1"); ok {
		t.Error("decoded a log for another account")
	}
	bad := l
	bad.Topics = append([]string{}, l.Topics...)
	bad.Topics[1] = gmxEventLog1
	if _, ok := decodeGMXPositionDecrease(bad, account, 1, "0x1"); ok {
		t.Error("decoded another event")
	}
	removed := l
	removed.Removed = true
	if _, ok := decodeGMXPositionDecrease(removed, account, 1, "0x1"); ok {
		t.Error("decoded a removed log")
	}
	if !(gmxPositionDecrease{OrderType: 7}).Liquidation() || (gmxPositionDecrease{OrderType: 6}).Liquidation() {
		t.Error("liquidation order type")
	}
	if gmxEventWord("0x00", gmxUintItems, "orderType") != nil || gmxEventWord(l.Data, gmxUintItems, "noSuchKey") != nil {
		t.Error("gmxEventWord on bad input")
	}
}
