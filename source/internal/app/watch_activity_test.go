package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/morpho"
	"accesslayer/internal/watch"
)

func activityBuilder(t *testing.T, sender core.Address) *watchPassBuilder {
	t.Helper()
	h := newTestHarness(t)
	owner := core.Address{19: 0x42}
	src := callerSource{chainID: 11155111, call: func(_ context.Context, method string, _ ...any) (json.RawMessage, error) {
		if method == "eth_getTransactionByHash" {
			return json.RawMessage(fmt.Sprintf(`{"from":"%s"}`, sender.LowerHex())), nil
		}
		return nil, fmt.Errorf("unexpected %s", method)
	}}
	return &watchPassBuilder{a: h.api, ctx: context.Background(), src: src, chain: 11155111, owner: owner, ownerKey: owner.Checksum(), at: 100, now: time.Now()}
}

func transferLog(token, from, to core.Address, value int64, idx int) watch.Log {
	l := watch.Log{Address: strings.ToLower(token.LowerHex()), Topics: []string{watch.TransferTopic, watch.AddressTopic(from), watch.AddressTopic(to)},
		Data: fmt.Sprintf("0x%064x", value), TxHash: fmt.Sprintf("0x%064x", idx+1), BlockNumber: "0x64", LogIndex: fmt.Sprintf("0x%x", idx)}
	raw, _ := json.Marshal(l)
	var out watch.Log
	_ = json.Unmarshal(raw, &out)
	logs, _ := watch.TopicLogs(context.Background(), callerSource{call: func(context.Context, string, ...any) (json.RawMessage, error) {
		return json.Marshal([]watch.Log{out})
	}}, nil, 100, 100)
	return logs[0]
}

// Each activity alert fires for its case, and a genuine token or a known counterparty
// raises none (no false alarms).
func TestActivityAlerts(t *testing.T) {
	fake := core.Address{19: 0xfa}
	scam := core.Address{19: 0x5c}
	watchTokenMeta.Store("11155111/"+fake.LowerHex(), tokenMeta{symbol: "USDC", name: "USD Coin", decimals: 6})
	watchTokenMeta.Store("11155111/"+scam.LowerHex(), tokenMeta{symbol: "Visit usdc-drop.xyz to claim", decimals: 18})
	watchTokenMeta.Store("11155111/"+morpho.USDC.LowerHex(), tokenMeta{symbol: "USDC", name: "USDC", decimals: 6})
	paidTo := morpho.Must("0x1234567890AbcdEF1234567890aBcdef12345678")
	lookalike := morpho.Must("0x1234000000000000000000000000000000005678")
	stranger := core.Address{19: 0x99}

	r := activityBuilder(t, stranger)
	labels := watchLabels(r.chain)
	known := watchKnownTokens(r.chain)
	genuine := map[string][]core.Address{}
	for a, s := range known {
		genuine[watch.CanonicalSymbol(s)] = append(genuine[watch.CanonicalSymbol(s)], a)
	}
	paid := map[core.Address]bool{paidTo: true}
	run := func(l watch.Log) { r.activityLog(l, labels, known, genuine, paid) }

	run(transferLog(morpho.USDC, stranger, r.owner, 1_000_000, 1)) // genuine USDC from a stranger: no alert
	run(transferLog(fake, stranger, r.owner, 1_000_000, 2))        // fake USDC
	run(transferLog(scam, stranger, r.owner, 1, 3))                // scam airdrop
	run(transferLog(morpho.USDC, lookalike, r.owner, 1, 4))        // lookalike of an address the user paid
	run(transferLog(morpho.USDC, r.owner, lookalike, 0, 5))        // zero-value transfer someone else made
	run(transferLog(morpho.USDC, paidTo, r.owner, 1_000_000, 6))   // the real counterparty: no alert

	kinds := map[string]int{}
	for _, al := range r.pass.Alerts {
		kinds[al.Kind]++
		t.Logf("%s %s: %s", al.Severity, al.Kind, al.Message)
	}
	for kind, want := range map[string]int{"fake_token": 1, "scam_token": 1, "address_poisoning": 1, "zero_transfer": 1} {
		if kinds[kind] != want {
			t.Errorf("%s alerts = %d, want %d", kind, kinds[kind], want)
		}
	}
	if len(r.pass.Alerts) != 4 || len(r.pass.Activity) != 6 {
		t.Fatalf("alerts %d, activity %d", len(r.pass.Alerts), len(r.pass.Activity))
	}

	// A zero-value transfer the user sent is not an alert.
	mine := activityBuilder(t, core.Address{19: 0x42})
	mine.activityLog(transferLog(morpho.USDC, mine.owner, lookalike, 0, 7), labels, known, genuine, paid)
	if len(mine.pass.Alerts) != 0 {
		t.Fatalf("the user's own zero transfer alerted: %+v", mine.pass.Alerts)
	}
}
