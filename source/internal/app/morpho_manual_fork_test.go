package app

import (
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestMorphoManualTestsOnAFork runs the commands of docs/testing/MORPHO-MANUAL-TESTS.md
// in its order through the chat tools a model calls (defi_read, morpho_action,
// morpho_manage), executes every wallet request on a fork of Sepolia, and checks the
// expected result the document states. The model's own wording is not tested here; the
// tool call it makes for each command is.
//
//	AL_MORPHO_FORK_RPC=http://127.0.0.1:8548 go test -run TestMorphoManualTestsOnAFork ./internal/app
func TestMorphoManualTestsOnAFork(t *testing.T) {
	f := newMorphoFork(t)
	setupMorphoForkDrafts(t, f.h, f.url, f.owner)
	read := func(what string) string {
		t.Helper()
		return runDefiTool(t, f.h, "defi_read", `{"what":"`+what+`"}`)
	}
	help := runDefiTool(t, f.h, "defi_read", `{"what":"help","topic":"morpho"}`)
	opens := func(section, tool, args string) {
		t.Helper()
		if tool == "morpho_action" {
			if code := runMorphoForkDraft(t, f.h, args); code != "" {
				t.Fatalf("%s: Morpho draft refused with %s", section, code)
			}
			f.execute()
			return
		}
		reply := runDefiTool(t, f.h, tool, args)
		if !strings.Contains(reply, "Opened your browser wallet") {
			t.Fatalf("%s: %s %s did not open the wallet: %s", section, tool, args, reply)
		}
		f.execute()
	}
	refused := func(section, tool, args, want string) {
		t.Helper()
		if tool == "morpho_action" {
			if code := runMorphoForkDraft(t, f.h, args); code != want {
				t.Fatalf("%s: Morpho draft returned %s, want %s", section, code, want)
			}
			return
		}
		reply := runDefiTool(t, f.h, tool, args)
		if !strings.Contains(reply, "Nothing was sent") || !strings.Contains(reply, want) {
			t.Fatalf("%s: %s %s = %s, want a refusal mentioning %q", section, tool, args, reply, want)
		}
	}
	must := func(section, got string, wants ...string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(got, w) {
				t.Fatalf("%s: reply lacks %q:\n%s", section, w, got)
			}
		}
	}

	// 1. Reads.
	must("1 help", help, "Morpho vaults", "my Morpho positions", "create Morpho market", "Morpho liquidations")
	must("1 vaults", read("morpho_vaults"), "optimex-usdc", "test-usdc", "c4-usdc", "morpho-usdc-v2", "timelock")
	must("1 markets", read("morpho_markets"), "weth-usdc", "Supply APY", "borrow APY", "Not created yet")
	must("1 positions", read("morpho_positions"), "Morpho positions")
	// The fork starts from live Sepolia, where this wallet may already hold positions and
	// where markets get created; pick two markets that do not exist yet.
	var fresh, freshDecimal string
	for _, k := range f.view().Creatable {
		if strings.HasPrefix(k, "weth-usdc-") && strings.Contains(k, "p") && freshDecimal == "" {
			freshDecimal = k
		} else if strings.HasPrefix(k, "weth-usdc-") && !strings.Contains(k, "p") && fresh == "" {
			fresh = k
		}
	}
	if fresh == "" || freshDecimal == "" {
		t.Skip("no uncreated weth-usdc markets left on this Sepolia state")
	}
	t.Logf("creating %s and %s", fresh, freshDecimal)

	// 2. Vault.
	opens("2.1", "morpho_action", `{"action":"vault_deposit","target":"optimex-usdc","amount":"5"}`)
	f.settle()
	must("2.2 history", read("morpho_history"), "Vault deposit", "confirmed on Ethereum Sepolia")
	opens("2.3", "morpho_action", `{"action":"vault_withdraw","target":"optimex-usdc","amount":"2"}`)
	opens("2.4", "morpho_action", `{"action":"vault_withdraw","target":"optimex-usdc","all":true}`)
	if strings.Contains(read("morpho_positions"), "Vault Optimex") {
		t.Fatal("2.4: the vault is still listed after withdraw all")
	}

	// 3. Lend and borrow.
	opens("3.1", "morpho_action", `{"action":"supply","target":"weth-usdc","amount":"5"}`)
	opens("3.2", "morpho_action", `{"action":"collateral_supply","target":"weth-usdc","amount":"0.01"}`)
	opens("3.3", "morpho_action", `{"action":"borrow","target":"weth-usdc","amount":"3"}`)
	must("3.3 review", f.review(), "Health factor", "liquidation if WETH falls to")
	must("3.4", read("morpho_positions"), "lent", "borrowed 3", "Health factor", "You can borrow", "You pay")
	opens("3.5", "morpho_action", `{"action":"borrow","target":"weth-usdc","amount":"9"}`)
	// 3.6 borrows all the room left to the liquidation line, so it falls under 1.10 at any
	// oracle price (the manual file's 1 USDC is refused only while ETH is under about $1,660).
	room := "1"
	if m := regexp.MustCompile(`weth-usdc:[^\n]*You can borrow ([0-9.]+) USDC more`).FindStringSubmatch(read("morpho_positions")); m != nil && !isZeroDecimal(m[1]) {
		room = m[1]
	}
	refused("3.6", "morpho_action", `{"action":"borrow","target":"weth-usdc","amount":"`+room+`"}`, "health_too_low")
	opens("3.7a", "morpho_action", `{"action":"repay","target":"weth-usdc","amount":"1"}`)
	opens("3.7b", "morpho_action", `{"action":"repay","target":"weth-usdc","all":true}`)
	last := f.bridge.calls[len(f.bridge.calls)-1]
	if last[len(last)-1].Summary.Kind != "morpho_approve" || last[len(last)-1].Summary.Amount != "0" {
		t.Fatalf("3.7: repay all does not end with an approval reset: %+v", last[len(last)-1].Summary)
	}
	opens("3.8", "morpho_action", `{"action":"collateral_withdraw","target":"weth-usdc","all":true}`)
	opens("3.9", "morpho_action", `{"action":"withdraw","target":"weth-usdc","all":true}`)
	if strings.Contains(read("morpho_positions"), "Market weth-usdc:") {
		t.Fatal("3.10: weth-usdc is still listed after closing it")
	}

	// 4. Refusals.
	refused("4.1", "morpho_action", `{"action":"borrow","target":"weth-usdc","amount":"1"}`, "no_collateral")
	refused("4.2", "morpho_action", `{"action":"repay","target":"weth-usdc","amount":"1"}`, "nothing_to_repay")
	refused("4.3", "morpho_action", `{"action":"vault_deposit","target":"optimex-usdc","amount":"100000"}`, "insufficient_funds")
	refused("4.3b", "morpho_action", `{"action":"borrow","target":"weth-usdc","amount":"1000"}`, "borrow_exceeds_available")

	// 6. Create a market (before 4a, which uses it), including the decimal-LLTV key form.
	must("6.1", read("morpho_markets"), "Not created yet", fresh, freshDecimal)
	opens("6.2", "morpho_manage", `{"action":"create_market","market":"`+fresh+`"}`)
	must("6.2 review", f.review(), "loan-to-value", "Chainlink ETH / USD")
	dotted := strings.Replace(freshDecimal, "p", ".", 1)
	opens("6.2b", "morpho_manage", `{"action":"create_market","market":"`+dotted+`"}`)
	refused("6.4", "morpho_manage", `{"action":"create_market","market":"`+fresh+`"}`, "already exists")
	refused("6.4b", "morpho_manage", `{"action":"create_market","market":"`+freshDecimal+`"}`, "already exists")

	// 4a. Rates.
	opens("R2", "morpho_action", `{"action":"supply","target":"`+fresh+`","amount":"3"}`)
	must("R2", read("morpho_positions"), "You earn")
	opens("R3", "morpho_action", `{"action":"collateral_supply","target":"`+fresh+`","amount":"0.01"}`)
	opens("R4", "morpho_action", `{"action":"borrow","target":"`+fresh+`","amount":"2"}`)
	m, ok := f.view().market(fresh)
	if !ok {
		t.Fatalf("R5: %s is not listed", fresh)
	}
	util, _ := strconv.ParseFloat(m.UtilizationPct, 64)
	supply, _ := strconv.ParseFloat(m.SupplyAPYPct, 64)
	borrow, _ := strconv.ParseFloat(m.BorrowAPYPct, 64)
	t.Logf("R5: utilization %.2f%%, borrow APY %.2f%%, supply APY %.2f%%", util, borrow, supply)
	if util < 60 || util > 70 || borrow <= 0 || supply <= 0 || supply >= borrow {
		t.Fatalf("R5: rates after the borrow: %+v", m)
	}
	if expect := borrow * util / 100; supply < expect-0.02 || supply > expect+0.02 {
		t.Fatalf("R5: supply APY %.2f is not borrow APY x utilization (%.2f)", supply, expect)
	}
	must("R6", read("morpho_positions"), "You earn", "You pay")
	opens("R9", "morpho_action", `{"action":"repay","target":"`+fresh+`","all":true}`)
	if m, _ := f.view().market(fresh); m.UtilizationPct != "0.00" {
		t.Fatalf("R9: utilization after repay all = %s", m.UtilizationPct)
	}
	opens("R10a", "morpho_action", `{"action":"collateral_withdraw","target":"`+fresh+`","all":true}`)
	opens("R10b", "morpho_action", `{"action":"withdraw","target":"`+fresh+`","all":true}`)

	// 5. Vault V2.
	opens("5.1", "morpho_action", `{"action":"vault_deposit","target":"morpho-usdc-v2","amount":"2"}`)
	must("5.1 review", f.review(), "(V2)")
	opens("5.2", "morpho_action", `{"action":"vault_withdraw","target":"morpho-usdc-v2","all":true}`)

	// 7. Your own vault, named as the user names it.
	opens("7.1", "morpho_manage", `{"action":"create_vault","asset":"USDC","name":"ORION"}`)
	must("7.1 review", f.review(), "owned by your wallet", "my-orion")
	f.settle()
	must("7.2", read("morpho_my_vaults"), "Your vault ORION", "No markets yet")
	opens("7.3", "morpho_manage", `{"action":"vault_cap","vault":"ORION","market":"weth-usdc","amount":"100"}`)
	opens("7.4", "morpho_manage", `{"action":"vault_cap","vault":"my-orion","market":"`+fresh+`","amount":"50"}`)
	opens("7.5", "morpho_action", `{"action":"vault_deposit","target":"ORION","amount":"4"}`)
	reqs := f.h.prompter.confirmReqs
	must("7.5 review", reqs[len(reqs)-1].Detail, "your own vault")
	opens("7.6", "morpho_manage", `{"action":"vault_reallocate","vault":"ORION","market":"weth-usdc","to_market":"`+fresh+`","amount":"2"}`)
	opens("7.7", "morpho_manage", `{"action":"vault_fee","vault":"ORION","amount":"5"}`)
	must("7.8", read("morpho_my_vaults"), "weth-usdc: cap 100", fresh+": cap 50", "fee 5.00%")
	refused("7.9", "morpho_manage", `{"action":"vault_fee","vault":"ORION","amount":"51"}`, "0 to 50")
	refused("7.x", "morpho_manage", `{"action":"vault_reallocate","vault":"ORION","market":"weth-usdc","to_market":"weth-usdc-86","amount":"1"}`, "two different markets")
	opens("7.10", "morpho_action", `{"action":"vault_withdraw","target":"ORION","all":true}`)

	// 8. Liquidations: the scan answers, and a healthy position is refused.
	scan := read("morpho_liquidations")
	t.Logf("8.1: %s", scan)
	if !strings.Contains(scan, "Morpho borrowers") && !strings.Contains(scan, "No open Morpho borrow positions") {
		t.Fatalf("8.1: %s", scan)
	}
	refused("8.2", "morpho_manage", `{"action":"liquidate","market":"weth-usdc","borrower":"0x70997970C51812dc3A010C7d01b50e0d17dc79C8"}`, "no debt")

	// Every action settles as confirmed, and history lists it.
	f.settle()
	rows, err := f.h.store.MorphoActions(f.ctx, f.owner.Checksum(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Status != "confirmed" {
			t.Errorf("%s %s settled as %s", r.Action, r.TargetKey, r.Status)
		}
	}
	t.Logf("%d wallet requests executed; %d recent history rows all confirmed", len(f.bridge.calls), len(rows))
	_ = big.NewInt
}
