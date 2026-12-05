package walletbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
)

const testTxID = "0x" + "ab12000000000000000000000000000000000000000000000000000000000000"

func histJSON(t *testing.T, items any) []railgunHistoryWire {
	t.Helper()
	raw, _ := json.Marshal(items)
	var out []railgunHistoryWire
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func amountW(kind, token, hex, cp string) map[string]any {
	return map[string]any{"kind": kind, "token": token, "amountHex": hex, "counterparty": cp, "poiValid": true}
}

func TestParseRailgunHistory(t *testing.T) {
	good := []map[string]any{
		{"txid": strings.TrimPrefix(testTxID, "0x"), "blockNumber": 100, "timestamp": 1790000000, "category": "shield",
			"amounts": []any{amountW("receive", testTokenUSDC, "0xf4240", "")}},
		{"txid": "0x" + strings.Repeat("CD", 32), "blockNumber": 300, "category": "transfer_send",
			"amounts": []any{amountW("send", testTokenUSDC, "0x1", testZkAddr), amountW("change", testTokenUSDC, "0x2", "")}},
		{"txid": "0x" + strings.Repeat("ef", 32), "category": "unknown", "amounts": []any{}},
		{"txid": "0x" + strings.Repeat("01", 32), "blockNumber": 200, "category": "unshield",
			"amounts": []any{amountW("unshield", testTokenUSDC, "0x3", "0x70997970C51812dc3A010C7d01b50e0d17dc79C8")}},
	}
	items, ok := parseRailgunHistory(histJSON(t, good))
	if !ok || len(items) != 4 {
		t.Fatalf("good history refused: %v %d", ok, len(items))
	}
	// Newest block first, unknown block last; txids are 0x and lowercase.
	if items[0].BlockNumber != 300 || items[1].BlockNumber != 200 || items[2].BlockNumber != 100 || items[3].BlockNumber != 0 {
		t.Fatalf("order: %d %d %d %d", items[0].BlockNumber, items[1].BlockNumber, items[2].BlockNumber, items[3].BlockNumber)
	}
	if items[0].TxID != "0x"+strings.Repeat("cd", 32) || items[2].TxID != testTxID {
		t.Fatalf("txids: %s %s", items[0].TxID, items[2].TxID)
	}
	if a := items[2].Amounts[0]; a.Amount.BigInt().Int64() != 1_000_000 || !a.POIValid || a.Kind != "receive" {
		t.Fatalf("amount: %+v", a)
	}
	if items[0].Amounts[0].Counterparty != testZkAddr || items[1].Amounts[0].Counterparty != "0x70997970C51812dc3A010C7d01b50e0d17dc79C8" {
		t.Fatalf("counterparties: %+v %+v", items[0].Amounts[0], items[1].Amounts[0])
	}

	bad := map[string]map[string]any{
		"short txid":         {"txid": "0x1234", "category": "shield", "amounts": []any{}},
		"html category":      {"txid": testTxID, "category": "<b>shield</b>", "amounts": []any{}},
		"unknown kind":       {"txid": testTxID, "category": "shield", "amounts": []any{amountW("steal", testTokenUSDC, "0x1", "")}},
		"bad token":          {"txid": testTxID, "category": "shield", "amounts": []any{amountW("receive", "0xnothex", "0x1", "")}},
		"bad amount":         {"txid": testTxID, "category": "shield", "amounts": []any{amountW("receive", testTokenUSDC, "-1", "")}},
		"bad counterparty":   {"txid": testTxID, "category": "shield", "amounts": []any{amountW("send", testTokenUSDC, "0x1", "javascript:alert(1)")}},
		"bad 0zk":            {"txid": testTxID, "category": "shield", "amounts": []any{amountW("send", testTokenUSDC, "0x1", "0zk1234")}},
		"future timestamp":   {"txid": testTxID, "category": "shield", "timestamp": 99999999999, "amounts": []any{}},
		"negative timestamp": {"txid": testTxID, "category": "shield", "timestamp": -1, "amounts": []any{}},
	}
	for name, item := range bad {
		if _, ok := parseRailgunHistory(histJSON(t, []any{item})); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	// A sender's 0zk address of another chain drops only that counterparty: the item and
	// the rest of the history stay.
	otherChain := core.EncodeZkAddress([32]byte{7}, [32]byte{8}, core.ChainID(1))
	items, ok = parseRailgunHistory(histJSON(t, []any{
		map[string]any{"txid": testTxID, "category": "transfer_receive", "amounts": []any{amountW("receive", testTokenUSDC, "0x5", otherChain)}},
		good[1],
	}))
	i := slices.IndexFunc(items, func(it RailgunHistoryItem) bool { return it.TxID == testTxID })
	if !ok || len(items) != 2 || i < 0 || len(items[i].Amounts) != 1 || items[i].Amounts[0].Counterparty != "" || items[i].Amounts[0].Amount.String() != "5" {
		t.Fatalf("another chain's counterparty: %+v, %v", items, ok)
	}

	dup := []any{good[0], good[0]}
	if _, ok := parseRailgunHistory(histJSON(t, dup)); ok {
		t.Error("duplicate txid accepted")
	}
	many := make([]any, maxRailgunHistoryItems+1)
	for i := range many {
		many[i] = map[string]any{"txid": testTxID, "category": "shield", "amounts": []any{}}
	}
	if _, ok := parseRailgunHistory(histJSON(t, many)); ok {
		t.Error("too many items accepted")
	}
	if items, ok := parseRailgunHistory(nil); !ok || len(items) != 0 {
		t.Error("empty history refused")
	}
}

func TestEngineHistoryCommandCarriesNothing(t *testing.T) {
	if err := validateEngineCommand(EngineCommand{Kind: EngineHistory}); err != nil {
		t.Fatal(err)
	}
	k := [32]byte{1}
	for name, c := range map[string]EngineCommand{
		"spending key": {Kind: EngineHistory, SpendingKey: &k},
		"shield key":   {Kind: EngineHistory, ShieldKey: &k},
		"recipient":    {Kind: EngineHistory, Recipient: testZkAddr},
		"token":        {Kind: EngineHistory, Token: testTokenUSDC},
	} {
		if validateEngineCommand(c) == nil {
			t.Errorf("history with %s accepted", name)
		}
	}
}

// A history command goes to the page and its checked reply comes back to the caller; a
// reply that fails the checks reaches the caller as invalid_reply.
func TestEngineHistoryRoundTrip(t *testing.T) {
	b := newTestInProcessBridge(t, Config{})
	req := engineTestRequest(&fakeRailgunProxy{}, func(context.Context, RailgunResult) {})
	req.SyncEvery = time.Hour
	sess := claimEngine(t, b, req)
	// Answer the first, periodic sync so the next command is ours.
	first := engineNext(t, b, sess.SessionToken)
	syncBody := `{"id":"` + first.ID + `","status":"ok","zkAddress":"` + testZkAddr + `","spendingPublicKey":"` + testSpendPub +
		`","scanComplete":true,"scanPercent":100,"balances":[]}`
	if code := engineReply(b, sess.SessionToken, syncBody); code != http.StatusOK {
		t.Fatalf("sync reply = %d", code)
	}

	run := func(body func(id string) string) (EngineReply, error) {
		type res struct {
			r   EngineReply
			err error
		}
		done := make(chan res, 1)
		go func() {
			r, err := b.RunEngine(context.Background(), EngineCommand{Kind: EngineHistory})
			done <- res{r, err}
		}()
		cmd := engineNext(t, b, sess.SessionToken)
		if cmd.Kind != "history" || cmd.SpendingKeyHex != "" || cmd.ShieldKeyHex != "" || cmd.AmountHex != "" {
			t.Fatalf("history command: %+v", cmd)
		}
		engineReply(b, sess.SessionToken, body(cmd.ID))
		out := <-done
		return out.r, out.err
	}

	r, err := run(func(id string) string {
		return `{"id":"` + id + `","status":"ok","history":[{"txid":"` + testTxID + `","blockNumber":7,"category":"transfer_receive",` +
			`"amounts":[{"kind":"receive","token":"` + testTokenUSDC + `","amountHex":"0x5","counterparty":"","poiValid":true}]}]}`
	})
	if err != nil || len(r.History) != 1 || r.History[0].TxID != testTxID || r.History[0].Amounts[0].Amount.BigInt().Int64() != 5 {
		t.Fatalf("history reply: %+v %v", r, err)
	}

	_, err = run(func(id string) string {
		return `{"id":"` + id + `","status":"ok","history":[{"txid":"nope","category":"shield","amounts":[]}]}`
	})
	var ec *ErrEngineCommand
	if !errorsAs(err, &ec) || ec.Code != "invalid_reply" {
		t.Fatalf("bad history reply: %v", err)
	}

	// A history reply may not smuggle transactions for signing.
	_, err = run(func(id string) string {
		return `{"id":"` + id + `","status":"ok","history":[],"calls":[{"to":"` + testTokenUSDC + `","data":"0x","valueHex":"0x0"}]}`
	})
	if !errorsAs(err, &ec) || ec.Code != "invalid_reply" {
		t.Fatalf("history with calls: %v", err)
	}
}

func errorsAs(err error, target **ErrEngineCommand) bool {
	e, ok := err.(*ErrEngineCommand)
	if ok {
		*target = e
	}
	return ok
}
