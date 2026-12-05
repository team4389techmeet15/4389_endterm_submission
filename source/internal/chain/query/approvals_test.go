package query

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// approvalLog is one Approval log of the fake node.
type approvalLog struct {
	block            uint64
	owner, spender   core.Address
	token            core.Address
	removed, badData bool
}

// logNode answers eth_getLogs from its logs and records each filter.
type logNode struct {
	logs    []approvalLog
	filters []map[string]any
}

func word(a core.Address) string { return "0x" + strings.Repeat("0", 24) + hex.EncodeToString(a[:]) }

func (n *logNode) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	if method != "eth_getLogs" || len(args) != 1 {
		return nil, fmt.Errorf("unexpected call %s", method)
	}
	filter := args[0].(map[string]any)
	n.filters = append(n.filters, filter)
	from, _ := strconv.ParseUint(strings.TrimPrefix(filter["fromBlock"].(string), "0x"), 16, 64)
	to, _ := strconv.ParseUint(strings.TrimPrefix(filter["toBlock"].(string), "0x"), 16, 64)
	topics := filter["topics"].([]any)
	var out []map[string]any
	for _, lg := range n.logs {
		if lg.block < from || lg.block > to || !strings.EqualFold(word(lg.owner), topics[1].(string)) ||
			!strings.EqualFold(lg.token.LowerHex(), filter["address"].(string)) {
			continue
		}
		data := "0x" + strings.Repeat("0", 63) + "1"
		if lg.badData {
			data = "0x01"
		}
		out = append(out, map[string]any{
			"address": lg.token.LowerHex(), "topics": []string{"0x" + hex.EncodeToString(registry.TopicApproval[:]), word(lg.owner), word(lg.spender)},
			"data": data, "blockNumber": "0x" + strconv.FormatUint(lg.block, 16), "transactionHash": "0x" + strings.Repeat("ab", 32),
			"transactionIndex": "0x0", "blockHash": "0x" + strings.Repeat("cd", 32), "logIndex": "0x0", "removed": lg.removed,
		})
	}
	return json.Marshal(out)
}

func blockOf(t *testing.T, v any) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(strings.TrimPrefix(v.(string), "0x"), 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// passAt is a read pass pinned to block head. ScanApprovals reads only its head.
func passAt(head uint64) *read.ReadPass { return &read.ReadPass{Head: read.Head{Number: head}} }

var (
	scanOwner = core.Address{0x0a}
	scanToken = core.Address{0x70}
)

func TestScanApprovalsWindows(t *testing.T) {
	a, b, c := core.Address{0x01}, core.Address{0x02}, core.Address{0x03}
	node := &logNode{logs: []approvalLog{
		{block: 295, owner: scanOwner, spender: a, token: scanToken},
		{block: 250, owner: scanOwner, spender: b, token: scanToken},
		{block: 201, owner: scanOwner, spender: c, token: scanToken},
		{block: 199, owner: scanOwner, spender: core.Address{0x04}, token: scanToken},
		{block: 260, owner: scanOwner, spender: a, token: scanToken},
	}}
	spenders, scannedFrom, err := ScanApprovals(t.Context(), passAt(300), node, scanToken, scanOwner, 201, 300, 40)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(spenders, []core.Address{a, b, c}) || scannedFrom != 201 {
		t.Fatalf("spenders = %v, scanned from %d", spenders, scannedFrom)
	}
	if len(node.filters) != 3 {
		t.Fatalf("calls = %d, want 3", len(node.filters))
	}
	wantRanges := [][2]uint64{{261, 300}, {221, 260}, {201, 220}}
	for i, f := range node.filters {
		lo, hi := blockOf(t, f["fromBlock"]), blockOf(t, f["toBlock"])
		if lo != wantRanges[i][0] || hi != wantRanges[i][1] || hi-lo+1 > 40 {
			t.Errorf("call %d covers %d..%d, want %v", i, lo, hi, wantRanges[i])
		}
		topics := f["topics"].([]any)
		if len(topics) != 2 || topics[0] != "0x"+hex.EncodeToString(registry.TopicApproval[:]) || topics[1] != word(scanOwner) {
			t.Errorf("call %d topics = %v", i, topics)
		}
		if f["address"] != scanToken.LowerHex() {
			t.Errorf("call %d address = %v", i, f["address"])
		}
	}
}

func TestScanApprovalsRefusesBadLogs(t *testing.T) {
	for name, lg := range map[string]approvalLog{
		"removed":      {block: 10, owner: scanOwner, spender: core.Address{1}, token: scanToken, removed: true},
		"short data":   {block: 10, owner: scanOwner, spender: core.Address{1}, token: scanToken, badData: true},
		"out of range": {block: 99, owner: scanOwner, spender: core.Address{1}, token: scanToken},
	} {
		node := &logNode{logs: []approvalLog{lg}}
		if name == "out of range" {
			// The node answers a log outside the asked window.
			node = &logNode{logs: []approvalLog{lg}}
			_, _, err := ScanApprovals(t.Context(), passAt(100), outOfRange{node}, scanToken, scanOwner, 1, 20, 10)
			if !errors.Is(err, read.ErrInconsistent) {
				t.Errorf("%s: err = %v", name, err)
			}
			continue
		}
		if _, _, err := ScanApprovals(t.Context(), passAt(100), node, scanToken, scanOwner, 1, 20, 10); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// outOfRange widens every filter, so the node returns logs outside the asked window.
type outOfRange struct{ node *logNode }

func (o outOfRange) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	filter := args[0].(map[string]any)
	wide := map[string]any{"fromBlock": "0x0", "toBlock": "0xffff", "address": filter["address"], "topics": filter["topics"]}
	return o.node.Call(ctx, method, wide)
}

func TestScanApprovalsRefusesBadRanges(t *testing.T) {
	node := &logNode{}
	for name, tc := range map[string]struct{ head, from, to, window uint64 }{
		"above head":  {100, 1, 101, 10},
		"from above":  {100, 50, 40, 10},
		"zero window": {100, 1, 50, 0},
	} {
		if _, _, err := ScanApprovals(t.Context(), passAt(tc.head), node, scanToken, scanOwner, tc.from, tc.to, tc.window); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(node.filters) != 0 {
		t.Fatalf("a refused scan sent %d requests", len(node.filters))
	}
}

// lyingNode answers every log filter with all its logs in the asked window, whatever
// token and owner the filter names.
type lyingNode struct{ logs []approvalLog }

func (n lyingNode) Call(ctx context.Context, method string, args ...any) (json.RawMessage, error) {
	filter := args[0].(map[string]any)
	var out []json.RawMessage
	for _, lg := range n.logs {
		honest := &logNode{logs: []approvalLog{lg}}
		raw, err := honest.Call(ctx, method, map[string]any{"fromBlock": filter["fromBlock"], "toBlock": filter["toBlock"],
			"address": lg.token.LowerHex(), "topics": []any{filter["topics"].([]any)[0], word(lg.owner)}})
		if err != nil {
			return nil, err
		}
		var one []json.RawMessage
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, err
		}
		out = append(out, one...)
	}
	return json.Marshal(out)
}

// A node that answers an Approval log of another token or another owner is inconsistent.
func TestScanApprovalsRefusesLogsOfAnotherTokenOrOwner(t *testing.T) {
	for name, lg := range map[string]approvalLog{
		"another token": {block: 10, owner: scanOwner, spender: core.Address{1}, token: core.Address{0x7e}},
		"another owner": {block: 10, owner: core.Address{0x0e}, spender: core.Address{1}, token: scanToken},
	} {
		if _, _, err := ScanApprovals(t.Context(), passAt(100), lyingNode{logs: []approvalLog{lg}}, scanToken, scanOwner, 1, 20, 10); !errors.Is(err, read.ErrInconsistent) {
			t.Errorf("%s: err = %v, want ErrInconsistent", name, err)
		}
	}
}

// ownerLogNode answers eth_getLogs with its raw logs, all at block 10, and records each filter.
type ownerLogNode struct {
	logs    []map[string]any
	filters []map[string]any
}

func (n *ownerLogNode) Call(_ context.Context, _ string, args ...any) (json.RawMessage, error) {
	filter := args[0].(map[string]any)
	n.filters = append(n.filters, filter)
	from, _ := strconv.ParseUint(strings.TrimPrefix(filter["fromBlock"].(string), "0x"), 16, 64)
	to, _ := strconv.ParseUint(strings.TrimPrefix(filter["toBlock"].(string), "0x"), 16, 64)
	out := []map[string]any{}
	if from <= 10 && 10 <= to { // every log of this node is at block 10
		out = n.logs
	}
	return json.Marshal(out)
}

func ownerLog(token core.Address, topics ...string) map[string]any {
	return map[string]any{
		"address": token.LowerHex(), "topics": topics, "data": "0x" + strings.Repeat("0", 63) + "1", "blockNumber": "0xa",
		"transactionHash": "0x" + strings.Repeat("ab", 32), "transactionIndex": "0x0", "blockHash": "0x" + strings.Repeat("cd", 32),
		"logIndex": "0x0", "removed": false,
	}
}

// The any-token scan (DA-146) asks with no address, keeps each ERC-20 Approval once, and
// skips what any contract may emit that is not one; a log for another owner still means
// the node answered wrong.
func TestScanOwnerApprovals(t *testing.T) {
	approval := "0x" + hex.EncodeToString(registry.TopicApproval[:])
	a, b, c, spender := core.Address{0xa1}, core.Address{0xb1}, core.Address{0xc1}, core.Address{0x51}
	badData := ownerLog(c, approval, word(scanOwner), word(spender))
	badData["data"] = "0x01"
	node := &ownerLogNode{logs: []map[string]any{
		ownerLog(a, approval, word(scanOwner), word(spender)),
		ownerLog(a, approval, word(scanOwner), word(spender)),
		ownerLog(b, approval, word(scanOwner), word(spender), "0x"+strings.Repeat("0", 63)+"7"), // ERC-721 token ID
		badData,
	}}
	got, err := ScanOwnerApprovals(t.Context(), passAt(100), node, scanOwner, 1, 20, 10)
	if err != nil || !slices.Equal(got, []TokenApproval{{Token: a, Spender: spender}}) {
		t.Fatalf("pairs = %+v, %v", got, err)
	}
	if len(node.filters) != 2 {
		t.Fatalf("filters = %d, want 2 windows", len(node.filters))
	}
	for _, f := range node.filters {
		if _, named := f["address"]; named {
			t.Fatalf("filter names a token: %v", f)
		}
	}
	wrong := &ownerLogNode{logs: []map[string]any{ownerLog(a, approval, word(core.Address{0x0e}), word(spender))}}
	if _, err := ScanOwnerApprovals(t.Context(), passAt(100), wrong, scanOwner, 1, 20, 10); !errors.Is(err, read.ErrInconsistent) {
		t.Fatalf("another owner: err = %v", err)
	}
	if _, err := ScanOwnerApprovals(t.Context(), passAt(10), node, scanOwner, 1, 20, 10); !errors.Is(err, ErrRefused) {
		t.Fatalf("above the head: err = %v", err)
	}
}
