package app

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/privacy/screen"
)

// The sample holds every plain ETH transfer and every direct USDC transfer() call of one
// mainnet and two Sepolia windows of 64 blocks, with senders and recipients as integer ids.
// scripts/bench/fetch-reident-sample.sh rebuilds it.
//
// Per transfer, the adversary sees one amount as the hosted model sees it and knows the
// window from the request time. Its anonymity set is the number of distinct senders, or of
// distinct recipients, in the window with a transfer of that asset that renders to the same
// string. A balance equal to one received transfer, as in a freshly funded wallet, is the
// recipient case. No balance is measured.
//
// Per account, the adversary sees one activity read: every transfer of the read assets that
// the account sent or received in the window, as the hosted read lists both directions by
// default. The account's key is what that read shows apart from line order, and its set is
// the number of accounts in the window with the same key.
const reidentSample = "testdata/reident/sample.json"

// reidentPage is the committed output of TestReidentificationAnonymitySets, which fails when
// the page differs from what the test computes.
const reidentPage = "../../docs/results/reident-anonymity.md"

type reidentFormat struct {
	name string
	show func(units *big.Int, decimals uint8, asset string) string
}

var reidentFormats = []reidentFormat{
	{"(a) exact", func(u *big.Int, d uint8, a string) string { return screen.FormatBalanceForModel(u, d, a, false) }},
	{"(b) previous hosted balance rounding", previousHostedRounding},
	{"(c) one significant digit", significantDigits(1)},
	{"(d) two significant digits", significantDigits(2)},
}

// significantDigits keeps the hosted dust bucket and rounds larger amounts half-up to digits significant digits.
func significantDigits(digits int) func(*big.Int, uint8, string) string {
	return func(units *big.Int, decimals uint8, asset string) string {
		if units.Sign() <= 0 {
			return "0 " + asset
		}
		if new(big.Int).Mul(units, big.NewInt(10_000)).Cmp(pow10Int(int(decimals))) < 0 {
			return "<0.0001 " + asset
		}
		factor := pow10Int(max(len(units.String())-digits, 0))
		rounded := new(big.Int).Add(units, new(big.Int).Rsh(factor, 1))
		rounded.Quo(rounded, factor).Mul(rounded, factor)
		return "~" + screen.FormatBalanceForModel(rounded, decimals, asset, false)
	}
}

// previousHostedRounding reproduces the hosted branch of FormatBalanceForModel before
// two-significant-digit rounding, for the 18- and 6-decimal assets of the sample.
func previousHostedRounding(units *big.Int, decimals uint8, asset string) string {
	scale := pow10Int(int(decimals))
	halfUp := func(dp int) *big.Int {
		n := new(big.Int).Mul(units, pow10Int(dp))
		n.Mul(n, big.NewInt(2)).Add(n, scale)
		return n.Quo(n, new(big.Int).Mul(scale, big.NewInt(2)))
	}
	switch {
	case units.Sign() <= 0:
		return "0 " + asset
	case new(big.Int).Mul(units, big.NewInt(10_000)).Cmp(scale) < 0:
		return "<0.0001 " + asset
	case new(big.Int).Mul(units, big.NewInt(100)).Cmp(scale) < 0:
		r := halfUp(4)
		if r.Int64() >= 100 {
			return "~0.01 " + asset
		}
		return "~" + strings.TrimRight(fmt.Sprintf("0.%04d", r.Int64()), "0") + " " + asset
	case units.Cmp(new(big.Int).Mul(scale, big.NewInt(1000))) < 0:
		r := halfUp(2)
		if r.Int64() >= 100_000 {
			return "~1000 " + asset
		}
		return fmt.Sprintf("~%d.%02d %s", r.Int64()/100, r.Int64()%100, asset)
	default:
		whole := halfUp(0)
		factor := pow10Int(max(len(whole.String())-3, 0))
		whole.Add(whole, new(big.Int).Rsh(factor, 1)).Quo(whole, factor).Mul(whole, factor)
		return "~" + whole.String() + " " + asset
	}
}

func pow10Int(exp int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exp)), nil)
}

type reidentTransfer struct {
	block    uint64
	from, to int
	units    *big.Int
	fee      *big.Int // plain ETH transfers only, at 21000 gas
}

type reidentAsset struct {
	decimals  uint8
	status    string
	lastKept  uint64
	transfers []reidentTransfer
}

type reidentWindow struct {
	name                  string
	chainID               int
	firstBlock, lastBlock uint64
	seconds               int64
	assets                map[string]reidentAsset
}

func loadReidentSample(t *testing.T) []reidentWindow {
	t.Helper()
	raw, err := os.ReadFile(reidentSample)
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Windows []struct {
			Name           string `json:"name"`
			ChainID        int    `json:"chain_id"`
			FirstBlock     uint64 `json:"first_block"`
			LastBlock      uint64 `json:"last_block"`
			FirstBlockTime int64  `json:"first_block_time"`
			LastBlockTime  int64  `json:"last_block_time"`
			Accounts       int    `json:"accounts"`
			Assets         map[string]struct {
				Decimals      uint8               `json:"decimals"`
				Found         int                 `json:"found"`
				Trimmed       bool                `json:"trimmed"`
				LastKeptBlock uint64              `json:"last_kept_block"`
				Transfers     [][]json.RawMessage `json:"transfers"`
			} `json:"assets"`
		} `json:"windows"`
	}
	if err := json.Unmarshal(raw, &sample); err != nil {
		t.Fatal(err)
	}
	var out []reidentWindow
	for _, w := range sample.Windows {
		if w.LastBlock-w.FirstBlock+1 != query.MaxActivityBlocks || (w.ChainID != 1 && w.ChainID != 11155111) {
			t.Fatalf("%s: window must cover %d blocks of mainnet or Sepolia", w.Name, query.MaxActivityBlocks)
		}
		rw := reidentWindow{name: w.Name, chainID: w.ChainID, firstBlock: w.FirstBlock, lastBlock: w.LastBlock,
			seconds: w.LastBlockTime - w.FirstBlockTime, assets: map[string]reidentAsset{}}
		for symbol, status := range map[string]string{"ETH": "confirmed", "USDC": "confirmed; contract call"} {
			a, ok := w.Assets[symbol]
			if !ok || a.Trimmed != (a.Found > len(a.Transfers)) || len(a.Transfers) > 5000 {
				t.Fatalf("%s %s: malformed sample entry", w.Name, symbol)
			}
			ra := reidentAsset{decimals: a.Decimals, status: status, lastKept: a.LastKeptBlock}
			for i, row := range a.Transfers {
				var tr reidentTransfer
				var amount, fee string
				ok := len(row) >= 4 && json.Unmarshal(row[0], &tr.block) == nil && json.Unmarshal(row[1], &tr.from) == nil &&
					json.Unmarshal(row[2], &tr.to) == nil && json.Unmarshal(row[3], &amount) == nil
				if ok && len(row) == 5 {
					ok = json.Unmarshal(row[4], &fee) == nil
				}
				tr.units, _ = new(big.Int).SetString(amount, 10)
				if fee != "" {
					tr.fee, _ = new(big.Int).SetString(fee, 10)
				}
				if !ok || tr.units == nil || tr.units.Sign() <= 0 || (fee != "") != (tr.fee != nil) || tr.block < w.FirstBlock ||
					tr.block > a.LastKeptBlock || a.LastKeptBlock > w.LastBlock || tr.from < 1 || tr.from > w.Accounts || tr.to < 1 || tr.to > w.Accounts {
					t.Fatalf("%s %s transfer %d: malformed %s", w.Name, symbol, i, row)
				}
				ra.transfers = append(ra.transfers, tr)
			}
			rw.assets[symbol] = ra
		}
		out = append(out, rw)
	}
	if len(out) == 0 || out[0].chainID != 1 {
		t.Fatal("the first window must be mainnet")
	}
	return out
}

type reidentStats struct {
	targets, unique, below5, below20, medianSet, p10Set, dust int
	medianErr, p90Err                                         float64
}

func reidentSender(tr reidentTransfer) int    { return tr.from }
func reidentRecipient(tr reidentTransfer) int { return tr.to }

// measureReident takes every transfer as a candidate and those at or above dustFloor as
// targets. A target's set is the number of distinct parties, senders or recipients as party
// picks them, whose transfers render alike.
func measureReident(transfers []reidentTransfer, value func(reidentTransfer) *big.Int, party func(reidentTransfer) int, dustFloor *big.Int, decimals uint8, asset string, show func(*big.Int, uint8, string) string) reidentStats {
	shown := make([]string, len(transfers))
	senders := make(map[string]map[int]bool)
	for i, tr := range transfers {
		shown[i] = show(value(tr), decimals, asset)
		if senders[shown[i]] == nil {
			senders[shown[i]] = map[int]bool{}
		}
		senders[shown[i]][party(tr)] = true
	}
	var st reidentStats
	var sizes []int
	var errs []float64
	scale := new(big.Rat).SetInt(pow10Int(int(decimals)))
	for i, tr := range transfers {
		if value(tr).Cmp(dustFloor) < 0 {
			continue
		}
		st.targets++
		size := len(senders[shown[i]])
		sizes = append(sizes, size)
		st.unique += b2i(size == 1)
		st.below5 += b2i(size < 5)
		st.below20 += b2i(size < 20)
		number := strings.TrimPrefix(strings.TrimSuffix(shown[i], " "+asset), "~")
		if value(tr).Sign() == 0 {
			continue
		}
		if strings.HasPrefix(number, "<") {
			st.dust++
			continue
		}
		approx, ok := new(big.Rat).SetString(number)
		if !ok {
			panic("unparsable amount " + shown[i])
		}
		actual := new(big.Rat).Quo(new(big.Rat).SetInt(value(tr)), scale)
		rel, _ := new(big.Rat).Quo(new(big.Rat).Abs(new(big.Rat).Sub(approx, actual)), actual).Float64()
		errs = append(errs, rel)
	}
	slices.Sort(sizes)
	slices.Sort(errs)
	if len(sizes) > 0 {
		st.medianSet, st.p10Set = nearestRank(sizes, 0.5), nearestRank(sizes, 0.1)
	}
	if len(errs) > 0 {
		st.medianErr, st.p90Err = nearestRank(errs, 0.5), nearestRank(errs, 0.9)
	}
	return st
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nearestRank[T cmp.Ordered](sorted []T, p float64) T {
	return sorted[max(int(math.Ceil(p*float64(len(sorted))))-1, 0)]
}

// readLine is one line of an account's activity read: its asset, whether the account sent
// it, and the transfer.
type readLine struct {
	asset string
	out   bool
	tr    reidentTransfer
}

// accountReads returns, per account, the lines of one activity read of the given assets:
// every transfer the account sent or received in the window. With two assets the window
// ends at the last block that both keep.
func accountReads(w reidentWindow, assets []string) map[int][]readLine {
	last := w.lastBlock
	for _, asset := range assets {
		last = min(last, w.assets[asset].lastKept)
	}
	by := map[int][]readLine{}
	for _, asset := range assets {
		for _, tr := range w.assets[asset].transfers {
			if tr.block > last {
				continue
			}
			by[tr.from] = append(by[tr.from], readLine{asset, true, tr})
			if tr.to != tr.from {
				by[tr.to] = append(by[tr.to], readLine{asset, false, tr})
			}
		}
	}
	return by
}

// readKey is what one hosted read of lines shows, apart from line order: each line's asset,
// status and direction, grouped by the counterparty, whose handle is the same for one
// address. shown adds what the line shows of its amount.
func readKey(w reidentWindow, lines []readLine, shown func(readLine) string) string {
	byPeer := map[int][]string{}
	for _, l := range lines {
		peer, dir := l.tr.to, "out"
		if !l.out {
			peer, dir = l.tr.from, "in"
		}
		byPeer[peer] = append(byPeer[peer], dir+" "+l.asset+" "+w.assets[l.asset].status+shown(l))
	}
	var groups []string
	for _, ls := range byPeer {
		slices.Sort(ls)
		groups = append(groups, strings.Join(ls, ","))
	}
	slices.Sort(groups)
	return strings.Join(groups, "|")
}

func TestReidentificationAnonymitySets(t *testing.T) {
	windows := loadReidentSample(t)
	var table strings.Builder
	table.WriteString("Generated by `TestReidentificationAnonymitySets` in `internal/app/reident_test.go` from `internal/app/testdata/reident/sample.json`.\n" +
		"From the repository root, `AL_REIDENT_OUT=\"$PWD/docs/results/reident-anonymity.md\" go test -count=1 -run TestReidentificationAnonymitySets ./internal/app/` writes it again.\n" +
		"The test fails when this page differs from its output at the same commit.\n\n")
	share := func(n, of int) string {
		if of == 0 {
			return "0 (n/a)"
		}
		return fmt.Sprintf("%d (%.1f%%)", n, 100*float64(n)/float64(of))
	}
	table.WriteString("Windows: ")
	for i, w := range windows {
		if i > 0 {
			table.WriteString("; ")
		}
		fmt.Fprintf(&table, "%s blocks %d to %d (%d s)", w.name, w.firstBlock, w.lastBlock, w.seconds)
	}
	table.WriteString(".\nPools: plain ETH transfers and direct USDC transfer() calls.\nTargets: transfers of at least 0.0001 units.\n" +
		"Per transfer, a set counts the distinct senders, or the distinct recipients, whose transfers of the asset in the window render alike.\n" +
		"Percentiles are nearest-rank.\nError is |shown - actual| / actual outside the dust bucket.\n")

	assets := []string{"ETH", "USDC"}
	mainnet := map[string][]reidentStats{}
	for _, by := range []struct {
		name  string
		party func(reidentTransfer) int
	}{{"senders", reidentSender}, {"recipients", reidentRecipient}} {
		fmt.Fprintf(&table, "\nPer transfer, sets of distinct %s:\n\n| Window | Asset | Format | Targets | Uniquely identified | Set < 5 | Set < 20 | Median set | P10 set | Median error | P90 error |\n|---|---|---|---|---|---|---|---|---|---|---|\n", by.name)
		for wi, w := range windows {
			for _, asset := range assets {
				a := w.assets[asset]
				floor := pow10Int(int(a.decimals) - 4)
				for _, f := range reidentFormats {
					st := measureReident(a.transfers, func(tr reidentTransfer) *big.Int { return tr.units }, by.party, floor, a.decimals, asset, f.show)
					if wi == 0 && by.name == "senders" {
						mainnet[asset] = append(mainnet[asset], st)
					}
					fmt.Fprintf(&table, "| %s | %s | %s | %d | %s | %s | %s | %d | %d | %.2f%% | %.2f%% |\n", w.name, asset, f.name, st.targets,
						share(st.unique, st.targets), share(st.below5, st.targets), share(st.below20, st.targets), st.medianSet, st.p10Set, 100*st.medianErr, 100*st.p90Err)
				}
			}
		}
	}

	// Adoption rule, on the mainnet window and sender sets only: among formats that leave at
	// most 1% of the targets uniquely identified on every asset, adopt the smallest worst-asset
	// median error. The recipient sets and the thin Sepolia windows are reported, not used.
	adopted, adoptedErr := -1, 0.0
	for i := range reidentFormats {
		eligible, worstErr := true, 0.0
		for _, asset := range assets {
			st := mainnet[asset][i]
			eligible = eligible && 100*st.unique <= st.targets
			worstErr = max(worstErr, st.medianErr)
		}
		if eligible && (adopted < 0 || worstErr < adoptedErr) {
			adopted, adoptedErr = i, worstErr
		}
	}
	if adopted < 0 {
		t.Fatal("no format leaves at most 1% of mainnet targets uniquely identified on every asset")
	}
	fmt.Fprintf(&table, "\nAdopted by the rule on %s sender sets: %s, worst-asset median error %.2f%%.\n", windows[0].name, reidentFormats[adopted].name, 100*adoptedErr)
	for _, asset := range assets {
		a := windows[0].assets[asset]
		for _, tr := range a.transfers {
			got, want := screen.FormatBalanceForModel(tr.units, a.decimals, asset, true), reidentFormats[adopted].show(tr.units, a.decimals, asset)
			if got != want {
				t.Errorf("%s: hosted FormatBalanceForModel(%s) = %q, adopted format %s gives %q", asset, tr.units, got, reidentFormats[adopted].name, want)
				break
			}
		}
	}

	coarse := reidentFormats[adopted].show
	keys := []struct {
		name  string
		shown func(w reidentWindow) func(readLine) string
	}{
		{"one-digit amount on every line (not adopted)", func(w reidentWindow) func(readLine) string {
			return func(l readLine) string {
				return " " + coarse(l.tr.units, w.assets[l.asset].decimals, l.asset)
			}
		}},
		{"references only (adopted)", func(reidentWindow) func(readLine) string {
			return func(readLine) string { return "" }
		}},
	}
	table.WriteString("\nPer account, one activity read shows every line that the account sent or received in the window, for the assets read.\n" +
		"A line shows its asset, status and direction, and one counterparty handle for each address.\n" +
		"The key leaves out line order, and the set counts the accounts in the window with the same key.\n" +
		"Accounts with k lines, at least one of 0.0001 units or more:\n\n| Window | Assets read | What one read shows | k = 1 | k = 2 | k >= 3 |\n|---|---|---|---|---|---|\n")
	uniqueK2 := map[string][]int{}
	for wi, w := range windows {
		for _, read := range [][]string{{"ETH"}, {"USDC"}, {"ETH", "USDC"}} {
			name := strings.Join(read, " and ")
			by := accountReads(w, read)
			for _, k := range keys {
				key, count := map[int]string{}, map[string]int{}
				for acct, lines := range by {
					key[acct] = readKey(w, lines, k.shown(w))
					count[key[acct]]++
				}
				cells := make([]string, 3)
				for bucket := range 3 {
					n, u := 0, 0
					for acct, lines := range by {
						if min(len(lines), 3)-1 != bucket || !slices.ContainsFunc(lines, func(l readLine) bool {
							return l.tr.units.Cmp(pow10Int(int(w.assets[l.asset].decimals)-4)) >= 0
						}) {
							continue
						}
						n++
						u += b2i(count[key[acct]] == 1)
					}
					cells[bucket] = fmt.Sprintf("%s of %d", share(u, n), n)
					if wi == 0 && bucket == 1 {
						uniqueK2[name] = append(uniqueK2[name], u)
					}
				}
				fmt.Fprintf(&table, "| %s | %s | %s | %s | %s | %s |\n", w.name, name, k.name, cells[0], cells[1], cells[2])
			}
		}
	}
	for _, asset := range assets {
		if u := uniqueK2[asset]; u[1] >= u[0] {
			t.Errorf("%s: mainnet accounts with two lines uniquely identified with references only (%d) are not below one-digit lines (%d)", asset, u[1], u[0])
		}
	}

	table.WriteString("\nExplain-transaction fee if shown rounded (plain ETH transfers, fee at 21000 gas, all transfers are targets):\n\n| Window | Transfers | Uniquely identified | Set < 5 | Median set | In dust bucket |\n|---|---|---|---|---|---|\n")
	for _, w := range windows {
		a := w.assets["ETH"]
		st := measureReident(a.transfers, func(tr reidentTransfer) *big.Int { return tr.fee }, reidentSender, big.NewInt(0), 18, "ETH", coarse)
		fmt.Fprintf(&table, "| %s | %d | %s | %s | %d | %s |\n", w.name, st.targets, share(st.unique, st.targets), share(st.below5, st.targets), st.medianSet, share(st.dust, st.targets))
	}

	t.Log("\n" + table.String())
	if out := os.Getenv("AL_REIDENT_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(table.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	committed, err := os.ReadFile(reidentPage)
	if err != nil {
		t.Fatal(err)
	}
	if string(committed) != table.String() {
		t.Errorf("%s differs from the computed output; write it again with AL_REIDENT_OUT", reidentPage)
	}
}

func TestChainResultsHideExactValuesFromHostedModels(t *testing.T) {
	const head = 7123456
	amount := core.UnitsFromUint64(123_456_789_012_345_678)
	fee := big.NewInt(21_000 * 1_234_567_891)
	for _, hosted := range []bool{true, false} {
		t.Run(map[bool]string{true: "hosted", false: "local"}[hosted], func(t *testing.T) {
			ctx := t.Context()
			h := newTestHarness(t)
			coord, text, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "How much ETH did I send yesterday?", nil, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(testMode(hosted), coord, 1), screened: text, seq: 1}
			result := query.Result{Head: read.Head{Number: head}, Transactions: []query.Transaction{{
				Hash: fmt.Sprintf("0x%x", sha256.Sum256([]byte("transfer"))), From: core.Address{0x32}, To: aliceAddr,
				Asset: "ETH", Units: amount, Decimals: 18, Block: head - 3, Status: "confirmed", FeeWei: fee,
			}}}
			activity, err := scope.screenChainResult(ctx, query.Request{Kind: query.KindActivity, Asset: "ETH", OutgoingOnly: true}, result)
			if err != nil {
				t.Fatal(err)
			}
			explain, err := scope.screenChainResult(ctx, query.Request{Kind: query.KindExplainTx}, result)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("activity: %s\nexplain: %s", activity, explain)
			both := string(activity) + string(explain)
			var act, exp map[string]json.RawMessage
			if json.Unmarshal(activity, &act) != nil || json.Unmarshal(explain, &exp) != nil {
				t.Fatalf("results are not JSON objects: %s %s", activity, explain)
			}
			if !hosted {
				for _, want := range []string{"0.123456789012345678 ETH", `"block":7123456`, `"total_base_units":{"ETH":"123456789012345678"}`, `"fee":"0.000025925925711 ETH"`} {
					if !strings.Contains(both, want) {
						t.Errorf("local result lost %s: %s", want, both)
					}
				}
				return
			}
			for _, secret := range []string{amount.String(), fee.String(), strconv.Itoa(head), `"block"`, `"fee_wei"`, `"total_base_units"`} {
				if strings.Contains(both, secret) {
					t.Errorf("hosted result contains %s: %s", secret, both)
				}
			}
			var lines []string
			var totals map[string]string
			var shownFee string
			if json.Unmarshal(act["transactions"], &lines) != nil || len(lines) != 1 ||
				!regexp.MustCompile(`^\[EXT_TX_[0-9]+\] confirmed \[AMT_[0-9]+\] ETH from \[EXT_ADDR_[0-9]+\] to \[EXT_ADDR_[0-9]+\]$`).MatchString(lines[0]) ||
				json.Unmarshal(act["totals"], &totals) != nil || len(totals) != 1 || !regexp.MustCompile(`^\[AMT_[0-9]+\] ETH$`).MatchString(totals["ETH"]) ||
				json.Unmarshal(exp["fee"], &shownFee) != nil || !regexp.MustCompile(`^\[AMT_[0-9]+\] ETH$`).MatchString(shownFee) ||
				act["note"] == nil || strings.Contains(both, "~") {
				t.Errorf("hosted result shows more than amount references: %s", both)
			}
			// Each handle keeps its exact value for the user's screen only.
			exact := map[string]bool{}
			for _, h := range regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`).FindAllString(both, -1) {
				if e, ok := coord.LookupExternalHandle(h); ok {
					entry, _ := coord.ResolveExternal(e)
					exact[entry.CanonicalValue] = true
				}
			}
			if !exact["0.123456789012345678 ETH"] || !exact["0.000025925925711 ETH"] || len(exact) != 2 {
				t.Errorf("amount handles hold %v", exact)
			}
		})
	}
}
