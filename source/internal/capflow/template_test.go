package capflow

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func transfersTool(log *transferLog) *Tool {
	return &Tool{
		Name: "draft_transfer", Effect: EffectWrite,
		Params: []Param{{Name: "transfers", Type: ListOf(TypeAny)}},
		Policy: TransfersPolicy("transfers", "recipient", "amount", "asset"),
		Run: func(_ context.Context, c *Call) (any, error) {
			log.calls = append(log.calls, map[string]string{"n": "1"})
			return "drafted", nil
		},
	}
}

func TestTransfersPolicy(t *testing.T) {
	var reasons []string
	conf := ConfirmerFunc(func(_ context.Context, c Confirmation) (bool, error) {
		reasons = append(reasons, c.Reason)
		return false, nil
	})
	log := &transferLog{}
	// A recipient the user gave: allowed.
	if _, err := run(t, Config{Tools: []*Tool{transfersTool(log)}, Confirmer: conf, Request: "send [ADDR_1] 0.1 ETH"},
		`draft_transfer(transfers=[{"recipient": "[ADDR_1]", "amount": "0.1", "asset": "ETH"}])`); err != nil || len(log.calls) != 1 {
		t.Fatalf("grounded transfer: %v", err)
	}
	// A recipient from a page: asks, naming the transfer.
	_, err := run(t, Config{Tools: []*Tool{webTool("[EXT_ADDR_1]"), transfersTool(log)}, Confirmer: conf, Request: "pay the page"},
		"p = fetch_page(url=\"https://example.test\")\ndraft_transfer(transfers=[{\"recipient\": p, \"amount\": \"1\", \"asset\": \"ETH\"}])")
	if err == nil || len(reasons) != 1 || !strings.Contains(reasons[0], "transfer 1: the recipient address comes from") {
		t.Fatalf("page recipient: %v %q", err, reasons)
	}
	// A negative amount in any transfer is refused without asking.
	reasons = nil
	_, err = run(t, Config{Tools: []*Tool{transfersTool(log)}, Confirmer: conf, Request: "send [ADDR_1]"},
		`draft_transfer(transfers=[{"recipient": "[ADDR_1]", "amount": -1, "asset": "ETH"}])`)
	var pe *Error
	if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "positive") || len(reasons) != 0 {
		t.Fatalf("negative: %v", err)
	}
}

func TestRunFixedBindsSlots(t *testing.T) {
	log := &transferLog{}
	a := &Agent{Tools: []*Tool{transfersTool(log)}}
	res, err := a.RunFixed(context.Background(), "send [ADDR_1] 0.1 ETH",
		"draft_transfer(transfers=[{\"recipient\": to, \"amount\": amount, \"asset\": \"ETH\"}])\nprint(\"ok\", amount)",
		map[string]string{"to": "[ADDR_1]", "amount": "0.1"})
	if err != nil || res.Err != nil || len(log.calls) != 1 || res.Text() != "ok 0.1" {
		t.Fatalf("res %+v err %v", res, err)
	}
	// A slot may not shadow a tool or a builtin.
	if _, err := a.RunFixed(context.Background(), "x", "pass", map[string]string{"print": "x"}); err == nil {
		t.Fatal("a slot named like a builtin was accepted")
	}
	if _, err := a.RunFixed(context.Background(), "x", "pass", map[string]string{"draft_transfer": "x"}); err == nil {
		t.Fatal("a slot named like a tool was accepted")
	}
}
