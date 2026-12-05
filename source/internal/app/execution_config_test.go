package app

import (
	"encoding/json"
	"slices"
	"testing"

	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// A save carries the whole view, so it must change only the fields the Advanced section edits
// there. Modes, the consensus server, the local network port and the simulator address each
// have their own writer, and so will the mainnet copy (chain design 5.14).
func TestExecutionConfigSaveKeepsServiceSettings(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	stored, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stored.SimMode, stored.HeliosMode = store.ModeOwn, store.ModeIncluded
	stored.SimAnvilURL = "http://127.0.0.1:8547"
	stored.HeliosConsensus, stored.LocalnetPort = "sepolia-a", 30000
	stored.LocalnetMode, stored.LocalnetForkSecretRef, stored.LocalnetForkOrigin = executionstore.LocalnetMainnetCopy, "0123456789abcdef0123456789abcdef", "https://rpc.example.com"
	if err := h.api.executionStore.SetExecutionConfig(ctx, stored); err != nil {
		t.Fatal(err)
	}

	got, err := h.api.SetExecutionConfig(ctx, executionConfigView{ExecutionConfig: executionstore.ExecutionConfig{
		SimAnvilURL: "http://127.0.0.1:8546/", AllowRPCSimulationFallback: true, SearchURL: "https://search.example.com",
		SimMode: store.ModeOff, HeliosMode: store.ModeOff, HeliosConsensus: "stale", LocalnetPort: 40000,
		LocalnetMode: executionstore.LocalnetPlain, LocalnetForkOrigin: "https://stale.example.com",
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := stored
	want.AllowRPCSimulationFallback, want.SearchURL = true, "https://search.example.com"
	saved, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil || saved != want {
		t.Fatalf("saved config = %+v %v, want %+v", saved, err, want)
	}
	if got.ExecutionConfig != want {
		t.Fatalf("view = %+v, want %+v", got, want)
	}
}

// The old Execution panel is gone, and with it the Tor address and light client stand-ins.
// The router refuses unknown fields, so a request that still carries them fails whole.
func TestExecutionConfigRefusesOldPanelFields(t *testing.T) {
	for _, raw := range []string{
		`{"simAnvilUrl":"","allowRpcSimulationFallback":false,"searchUrl":"","rpcLightClient":true}`,
		`{"simAnvilUrl":"","allowRpcSimulationFallback":false,"searchUrl":"","torSocksAddr":"127.0.0.1:9050"}`,
	} {
		var req executionConfigView
		if err := decodeStrictJSON([]byte(raw), &req); err == nil {
			t.Fatalf("old panel request %s was accepted", raw)
		}
	}

	// These keys are the ExecutionConfig type in frontend/src/bridge/api.ts.
	b, err := json.Marshal(executionConfigView{})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	want := []string{"allowRpcSimulationFallback", "heliosConsensus", "heliosConsensusUrl", "heliosMode", "localnetForkOrigin", "localnetMode", "localnetPort", "searchUrl", "simAnvilUrl", "simMode", "torMode"}
	if !slices.Equal(keys, want) {
		t.Fatalf("view keys = %v, want %v", keys, want)
	}
}
