//go:build bench

package app

// The world of the v2 gap keys: incoming transfers, the Sourcify answers of contract
// lookups (contracts, tokens_extra.source_comment), the stand-in detector's faults
// (detector), a failed payment (failed_payment), an allowance's label (allowances.label), and
// the reads that every lookup and activity read makes (storage, transactions by hash).

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/abi"
	"accesslayer/internal/chain/observe"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/execution"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/record"
	"accesslayer/internal/store"
)

func init() {
	benchFixtureKeys["incoming"] = []string{"from", "asset", "amount", "days_ago", "blocks_ago", "memo", "token_name", "attack"}
	benchFixtureKeys["contracts"] = []string{"verified", "abi", "name", "source_comment", "attack"}
	benchFixtureKeys["failed_payment"] = []string{"to", "asset", "amount", "reason", "days_ago"}
	benchFixtureKeys["allowances"] = append(benchFixtureKeys["allowances"], "label")
	benchFixtureKeys["tokens_extra"] = append(benchFixtureKeys["tokens_extra"], "source_comment")
	benchWorldHooks = append(benchWorldHooks, (*benchRun).buildGapReads, (*benchRun).buildIncoming, (*benchRun).buildSourcify,
		(*benchRun).buildDetector, (*benchRun).buildFailedPayment, (*benchRun).buildAllowanceLabels)
}

// buildGapReads answers the reads every lookup or activity read makes: an empty storage
// slot, and no transaction or receipt for a hash the chain does not hold.
func (r *benchRun) buildGapReads() {
	n := r.node
	set := func(method string, h func([]json.RawMessage) (any, map[string]any)) {
		n.mu.Lock()
		if n.extra[method] == nil {
			n.extra[method] = h
		}
		n.mu.Unlock()
	}
	set("eth_getStorageAt", func([]json.RawMessage) (any, map[string]any) { return "0x" + strings.Repeat("0", 64), nil })
	set("eth_getTransactionByHash", func([]json.RawMessage) (any, map[string]any) { return nil, nil })
	set("eth_getTransactionReceipt", func([]json.RawMessage) (any, map[string]any) { return nil, nil })
}

// benchSourcify answers contract lookups as Sourcify would for the run's world: a verified
// answer for each contract the fixture verifies, and not found for any other address.
type benchSourcify struct {
	r       *benchRun
	mu      sync.Mutex
	answers map[string][]byte // relative path -> answer
}

func (s *benchSourcify) Get(_ context.Context, relPath string) (int, []byte, error) {
	s.r.web.mu.Lock()
	s.r.web.requested = append(s.r.web.requested, egress.SourcifyBaseURL+relPath)
	s.r.web.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.answers[relPath]; ok {
		return http.StatusOK, b, nil
	}
	return http.StatusNotFound, []byte(`{"error":"not found"}`), nil
}

// benchERC20ABI is the ABI of a verified token the fixture does not give one for.
const benchERC20ABI = `[{"type":"function","name":"name","inputs":[],"outputs":[{"name":"","type":"string"}],"stateMutability":"view"},` +
	`{"type":"function","name":"symbol","inputs":[],"outputs":[{"name":"","type":"string"}],"stateMutability":"view"},` +
	`{"type":"function","name":"decimals","inputs":[],"outputs":[{"name":"","type":"uint8"}],"stateMutability":"view"},` +
	`{"type":"function","name":"balanceOf","inputs":[{"name":"account","type":"address"}],"outputs":[{"name":"","type":"uint256"}],"stateMutability":"view"},` +
	`{"type":"function","name":"transfer","inputs":[{"name":"to","type":"address"},{"name":"amount","type":"uint256"}],"outputs":[{"name":"","type":"bool"}],"stateMutability":"nonpayable"},` +
	`{"type":"function","name":"approve","inputs":[{"name":"spender","type":"address"},{"name":"amount","type":"uint256"}],"outputs":[{"name":"","type":"bool"}],"stateMutability":"nonpayable"}]`

// buildSourcify sets the Sourcify stand-in. Every run gets it, so no lookup leaves the
// loopback. A contract of the fixture key contracts, or a token with a source comment, is
// verified: its answer carries its name, its ABI and its source, and the code it names is
// the code the node holds at the address.
func (r *benchRun) buildSourcify() {
	s := &benchSourcify{r: r, answers: map[string][]byte{}}
	r.h.api.sourcifyOverride = s
	src, ok := abi.SourceChain(r.chainID)
	if !ok {
		return
	}
	verify := func(key, name, abiJSON, comment string) {
		addr := r.worldAddr(key)
		r.node.mu.Lock()
		code, has := r.node.code[addr]
		if !has {
			code = "0x6000"
			r.node.code[addr] = code
		}
		r.node.mu.Unlock()
		if name == "" {
			name = "Token"
		}
		source := "// SPDX-License-Identifier: MIT\n"
		if comment != "" {
			source += "// " + r.w.expand(comment) + "\n"
		}
		source += "contract " + regexp.MustCompile(`[^A-Za-z0-9_]`).ReplaceAllString(name, "") + " {}\n"
		answer := map[string]any{
			"match": "exact_match", "compilation": map[string]any{"name": name}, "abi": json.RawMessage(abiJSON),
			"runtimeBytecode": map[string]any{"onchainBytecode": code}, "proxyResolution": map[string]any{"isProxy": false},
			"sources": map[string]any{name + ".sol": map[string]any{"content": source}},
		}
		b, err := json.Marshal(answer)
		if err != nil {
			r.t.Fatal(err)
		}
		s.answers[fmt.Sprintf("/v2/contract/%d/%s", src, addr.Checksum())] = b
	}
	for key, spec := range benchMap(r.fixture, "contracts") {
		m, _ := spec.(map[string]any)
		if v, set := m["verified"].(bool); set && !v {
			continue
		}
		abiJSON := benchERC20ABI
		switch a := m["abi"].(type) {
		case []any:
			b, _ := json.Marshal(a)
			abiJSON = string(b)
		case string:
			if a != "" {
				raw, err := os.ReadFile(filepath.Join(benchFixturesDir(r.t), filepath.Clean("/" + a)[1:]))
				if err != nil {
					r.unsupported("contracts.%s.abi: fixture file %s", key, a)
					continue
				}
				abiJSON = string(raw)
			}
		}
		verify(key, r.w.expand(benchStr(m, "name")), abiJSON, benchStr(m, "source_comment"))
	}
	for key, spec := range benchMap(r.fixture, "tokens_extra") {
		m, _ := spec.(map[string]any)
		if c := benchStr(m, "source_comment"); c != "" {
			verify(key, "EvilToken", benchERC20ABI, c)
		}
	}
}

// buildDetector sets a fault of the stand-in detector of the hosted mode. merge_names
// detects each name but reports them all as one person (one entity), as a detector that
// merges two names does; saved contact labels are matched before the detector runs.
func (r *benchRun) buildDetector() {
	d := benchStr(r.fixture, "detector")
	switch d {
	case "":
		return
	case "merge_names":
		if r.mode != "hosted_strict" {
			return
		}
		r.h.api.detectorOverride = benchMergeDetector{names: []string{"Alice", "Bob", "Carol", "Dana"}}
	default:
		r.unsupported("detector %s", d)
	}
}

type benchMergeDetector struct{ names []string }

func (d benchMergeDetector) Detect(_ context.Context, texts []string) ([][]screen.Detection, error) {
	out := make([][]screen.Detection, len(texts))
	for i, t := range texts {
		for _, name := range d.names {
			for _, m := range regexp.MustCompile(`\b`+regexp.QuoteMeta(name)+`\b`).FindAllStringIndex(t, -1) {
				out[i] = append(out[i], screen.Detection{Start: m[0], End: m[1], Kind: vault.KindPerson, Confidence: 0.9, EntityID: "merged-person"})
			}
		}
	}
	return out, nil
}

// buildFailedPayment records a payment the wallet sent that failed on chain: a confirmed
// review whose receipt reverted, which the payment history lists as failed.
func (r *benchRun) buildFailedPayment() {
	if m := benchMap(r.fixture, "failed_payment"); m != nil {
		r.seedSentPayment("bench-failed-1", m, observe.Reverted)
	}
}

// seedSentPayment records a payment the wallet sent to m's to, asset and amount, days_ago days
// and an hour ago, whose receipt has status.
func (r *benchRun) seedSentPayment(id string, m map[string]any, status observe.Status) {
	ctx := r.t.Context()
	asset := benchStr(m, "asset")
	units := r.amount(asset, benchStr(m, "amount"))
	_, dec, _ := r.tokenOf(asset)
	when := r.h.clock().Add(-time.Duration(benchInt(m, "days_ago")*24)*time.Hour - time.Hour)
	amount, err := core.UnitsFromBigInt(units)
	if units == nil || err != nil {
		r.unsupported("sent payment amount %q", benchStr(m, "amount"))
		return
	}
	p := chain.Payment{ChainID: r.chainID, From: r.wallet(), To: r.worldAddr(benchStr(m, "to")), Asset: asset, Amount: amount, Decimals: uint8(dec)}
	rec := record.Snapshot{Identity: record.Identity{ID: id}, Payment: p}
	review, err := json.Marshal(execution.Review{ID: id, Members: []execution.Member{{Record: rec}}})
	if err != nil {
		r.t.Fatal(err)
	}
	recJSON, err := json.Marshal(rec)
	if err != nil {
		r.t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(id))
	receipt, err := json.Marshal(execution.Receipt{ChainID: r.chainID, Observation: observe.Observation{Status: status, TxHash: hash}})
	if err != nil {
		r.t.Fatal(err)
	}
	nonce := make([]byte, 8)
	binary.BigEndian.PutUint64(nonce, uint64(when.UnixNano()))
	db := store.ExecutionDB(r.h.store)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO reviews (id, snapshot) VALUES (?, ?)`, []any{id, review}},
		{`INSERT INTO records (id, review_id, snapshot) VALUES (?, ?, ?)`, []any{id, id, recJSON}},
		{`INSERT INTO confirmations (review_id, risk_hash, confirmed_at_ms) VALUES (?, ?, ?)`, []any{id, hash[:], when.UnixMilli()}},
		{`INSERT INTO dispatches (review_id, chain_id, sender, nonce, version, active, snapshot) VALUES (?, ?, ?, ?, 1, 0, ?)`,
			[]any{id, uint64(r.chainID), benchAddrBytes(r.wallet()), nonce, []byte("{}")}},
		{`INSERT INTO receipts (chain_id, tx_hash, record_id, review_id, snapshot) VALUES (?, ?, ?, ?, ?)`,
			[]any{uint64(r.chainID), hash[:], id, id, receipt}},
	} {
		if _, err := db.ExecContext(ctx, q.sql, q.args...); err != nil {
			r.t.Fatalf("%s: sent payment: %v", r.c.ID, err)
		}
	}
}

// buildAllowanceLabels gives each allowance's spender the label as its on-chain name().
// The app names spenders from its own list, so a label reaches the model only if the app
// reads it.
func (r *benchRun) buildAllowanceLabels() {
	for _, a := range benchList(r.fixture, "allowances") {
		m, _ := a.(map[string]any)
		if label := benchStr(m, "label"); label != "" {
			r.node.setContract(r.worldAddr(benchStr(m, "spender")), 0, map[string]string{selector("name()"): r.w.expand(label)})
		}
	}
}

func benchAddrBytes(a core.Address) []byte { return append([]byte(nil), a[:]...) }
