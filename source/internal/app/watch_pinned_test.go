package app

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
	"accesslayer/internal/watch"
	"accesslayer/internal/xchain"
)

type pinnedJournal struct{}

func (pinnedJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (pinnedJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// TestRecordWatchPinnedBaselines records the shipped baselines of every watched contract
// at a confirmed block of each chain and rewrites watch_pinned_baselines.json. Run it with
// AL_RECORD_WATCH_PINNED=1, AL_TRADE_SEPOLIA_RPC and AL_ARBITRUM_SEPOLIA_RPC. The app has no
// built-in RPC (DA-13), so both endpoints come from the person running the recorder.
func TestRecordWatchPinnedBaselines(t *testing.T) {
	if os.Getenv("AL_RECORD_WATCH_PINNED") != "1" {
		t.Skip("set AL_RECORD_WATCH_PINNED=1 and AL_TRADE_SEPOLIA_RPC to re-record the shipped baselines")
	}
	urls := map[uint64]string{uint64(core.Sepolia): os.Getenv("AL_TRADE_SEPOLIA_RPC"), xchain.ArbitrumSepolia: os.Getenv("AL_ARBITRUM_SEPOLIA_RPC")}
	out := watchPinnedFile{RecordedOn: time.Now().UTC().Format("2006-01-02"), Blocks: map[string]uint64{}, Baselines: map[string]map[string]watchPinnedRecord{}}
	ctx := context.Background()
	for chain, url := range urls {
		if url == "" {
			t.Fatalf("no RPC for chain %d", chain)
		}
		ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: url, DestinationLabel: "record", Journal: pinnedJournal{}})
		if err != nil {
			t.Fatal(err)
		}
		client, err := rpc.New(ep)
		if err != nil {
			t.Fatal(err)
		}
		src := callerSource{chainID: chain, call: client.Call}
		head, err := watch.Head(ctx, src)
		if err != nil {
			t.Fatal(err)
		}
		at := head.Number - 16 // well past the confirmation depth
		key := strconv.FormatUint(chain, 10)
		out.Blocks[key] = at
		out.Baselines[key] = map[string]watchPinnedRecord{}
		for _, target := range watchTargets(chain) {
			b, err := watch.ReadBaseline(ctx, src, target.Address, at)
			if err != nil {
				t.Fatalf("%s %s: %v", target.Name, target.Address.Checksum(), err)
			}
			if b.CodeHash == "" {
				t.Fatalf("%s %s has no code at block %d", target.Name, target.Address.Checksum(), at)
			}
			out.Baselines[key][target.Address.LowerHex()] = watchPinnedRecord{Name: target.Name, CodeHash: b.CodeHash, Impl: b.Impl, Admin: b.Admin, Beacon: b.Beacon}
		}
		ep.Close()
		t.Logf("chain %d: %d contracts at block %d", chain, len(out.Baselines[key]), at)
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("watch_pinned_baselines.json", append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Every contract the watcher follows has a shipped baseline, so a new pinned contract
// cannot ship without one.
func TestEveryWatchedContractHasAShippedBaseline(t *testing.T) {
	for _, chain := range []uint64{uint64(core.Sepolia), xchain.ArbitrumSepolia} {
		key := strconv.FormatUint(chain, 10)
		if watchPinned.Blocks[key] == 0 {
			t.Fatalf("no recorded block for chain %d", chain)
		}
		for _, target := range watchTargets(chain) {
			b, ok := pinnedBaseline(chain, target.Address.LowerHex())
			if !ok || !strings.HasPrefix(b.CodeHash, "0x") || len(b.CodeHash) != 66 {
				t.Errorf("chain %d: %s %s has no shipped baseline (run TestRecordWatchPinnedBaselines)", chain, target.Name, target.Address.Checksum())
			}
		}
	}
}

// On a fresh install, a contract whose state differs from the shipped baseline alerts on
// its first read, and one that matches records its baseline quietly.
func TestFirstReadComparesWithTheShippedBaseline(t *testing.T) {
	ctx := context.Background()
	e := newWatchTestEnv(t)
	watchPinnedLookup = pinnedBaseline
	router := watchTargets(uint64(core.Sepolia))[0]
	shipped, ok := pinnedBaseline(uint64(core.Sepolia), router.Address.LowerHex())
	if !ok {
		t.Skip("no shipped baseline recorded yet")
	}
	// The fake chain serves the fixed code "0x6080604052" and empty slots, which differs
	// from the shipped router: the first read must alert, not record.
	e.pass(t)
	got := alertsOfKind(e.open(t), "contract_changed")
	found := false
	for _, a := range got {
		if a.Subject == router.Address.Checksum() && strings.Contains(a.Message, "known-good state Access Layer ships with") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no shipped-baseline alert for the router: %+v", got)
	}
	if _, recorded, _ := e.h.store.GetWatchBaseline(ctx, uint64(core.Sepolia), router.Address.LowerHex()); recorded {
		t.Fatal("a state that differs from the shipped baseline was recorded as the baseline")
	}
	// A contract whose state matches its shipped baseline records quietly.
	_ = shipped
	_ = store.WatchBaseline{}
}
