//go:build record

// TestRecordStakingReads calls every staking read of stake.go on a copy of mainnet and
// writes what each call returned to testdata/staking_reads.txt. Run it through
// scripts/record-pinned-addresses.sh --chain anvil --staking-reads, which starts the pinned
// Anvil. The test resets that Anvil to the source endpoint in AL_RECORD_SOURCE_URL, which
// it never prints. Every call is a read at one block, and no account address is sent.

package quote

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

var (
	recordAnvil = flag.String("anvil", "", "127.0.0.1:<port> of the pinned Anvil")
	recordBlock = flag.Uint64("block", 0, "block to read at; 0 reads the newest block of the source")
)

const stakingReadsPath = "testdata/staking_reads.txt"

// stakingSignatures names each staking read selector of stake.go.
var stakingSignatures = map[[4]byte]string{
	selectorIsStakingPaused:         "isStakingPaused()",
	selectorGetCurrentStakeLimit:    "getCurrentStakeLimit()",
	selectorTokensPerStEth:          "tokensPerStEth()",
	selectorGetAddress:              "getAddress(bytes32)",
	selectorGetDepositEnabled:       "getDepositEnabled()",
	selectorGetMinimumDeposit:       "getMinimumDeposit()",
	selectorGetDepositFee:           "getDepositFee()",
	selectorGetMaximumDepositAmount: "getMaximumDepositAmount()",
	selectorGetExchangeRate:         "getExchangeRate()",
}

// recordedCall is one eth_call that a staking read made, with its return data.
type recordedCall struct {
	to       core.Address
	selector [4]byte
	arg      []byte
	out      []byte
}

// recordingCaller passes each call to the pinned read pass and keeps what it returned.
type recordingCaller struct {
	pass  Caller
	calls []recordedCall
}

func (r *recordingCaller) CallContract(ctx context.Context, to core.Address, data []byte) ([]byte, error) {
	out, err := r.pass.CallContract(ctx, to, data)
	if err != nil {
		return nil, err
	}
	if len(data) < 4 {
		return nil, fmt.Errorf("call without a selector")
	}
	r.calls = append(r.calls, recordedCall{to: to, selector: [4]byte(data[:4]), arg: data[4:], out: out})
	return out, nil
}

type recordJournal struct{}

func (recordJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (recordJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

func TestRecordStakingReads(t *testing.T) {
	source := os.Getenv("AL_RECORD_SOURCE_URL")
	if source == "" || *recordAnvil == "" {
		t.Fatalf("AL_RECORD_SOURCE_URL and -anvil are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{
		RawURL: "http://" + *recordAnvil, DestinationLabel: "record", Journal: recordJournal{}, ResponseHeaderTimeout: time.Minute,
	})
	if err != nil || ep.Class() != egress.ClassLoopbackHTTP {
		t.Fatalf("-anvil must be a loopback address: %v", err)
	}
	defer ep.Close()

	fork := map[string]any{"jsonRpcUrl": source}
	if *recordBlock != 0 {
		fork["blockNumber"] = *recordBlock
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "anvil_reset", "params": []any{map[string]any{"forking": fork}}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ep.PostJSON(ctx, body)
	if err != nil {
		t.Fatalf("anvil_reset: transport error")
	}
	var reset struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	// A remote error keeps only its code, because Anvil can echo the source endpoint.
	if resp.StatusCode != 200 || json.Unmarshal(resp.Body, &reset) != nil || reset.Error != nil {
		t.Fatalf("anvil_reset to the source failed (HTTP %d)", resp.StatusCode)
	}

	client, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(client, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil || protocols.Lido == nil || protocols.RocketPool == nil {
		t.Fatalf("the 31337 list has no Lido or Rocket Pool section: %v", err)
	}
	rc := &recordingCaller{}
	var (
		paused    bool
		limit     core.Units
		wstPerSt  core.Units
		rocket    RocketStateView
		readsDone bool
	)
	head, err := reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		rc.pass, rc.calls = pass, nil
		var err error
		if paused, limit, err = LidoState(ctx, rc, *protocols.Lido); err != nil {
			return fmt.Errorf("LidoState: %w", err)
		}
		if wstPerSt, err = WstETHPerStETH(ctx, rc, *protocols.Lido); err != nil {
			return fmt.Errorf("WstETHPerStETH: %w", err)
		}
		if rocket, err = RocketState(ctx, rc, *protocols.RocketPool); err != nil {
			return fmt.Errorf("RocketState: %w", err)
		}
		readsDone = true
		return nil
	})
	if err != nil || !readsDone {
		t.Fatalf("staking reads at the source head: %v", err)
	}
	if *recordBlock != 0 && head.Number != *recordBlock {
		t.Fatalf("read at block %d, want %d", head.Number, *recordBlock)
	}

	// Each selector of stake.go answered exactly as often as the reads use it.
	want := map[[4]byte]int{
		selectorIsStakingPaused: 1, selectorGetCurrentStakeLimit: 1, selectorTokensPerStEth: 1, selectorGetAddress: 2,
		selectorGetDepositEnabled: 1, selectorGetMinimumDeposit: 1, selectorGetDepositFee: 1, selectorGetMaximumDepositAmount: 1,
		selectorGetExchangeRate: 1,
	}
	got := map[[4]byte]int{}
	for _, c := range rc.calls {
		got[c.selector]++
	}
	for sel, n := range want {
		if got[sel] != n {
			t.Errorf("%s answered %d times, want %d", stakingSignatures[sel], got[sel], n)
		}
	}
	if len(got) != len(want) {
		t.Errorf("the reads called %d selectors, want %d", len(got), len(want))
	}
	if rocket.DepositPool != protocols.RocketPool.DepositPool {
		t.Errorf("RocketStorage resolves the deposit pool to %s, not the pinned %s", rocket.DepositPool.Checksum(), protocols.RocketPool.DepositPool.Checksum())
	}
	if t.Failed() {
		return
	}

	names := map[core.Address]string{
		protocols.Lido.StETH: "stETH", protocols.Lido.WstETH: "wstETH", protocols.RocketPool.Storage: "RocketStorage",
		protocols.RocketPool.DepositPool: "rocketDepositPool", protocols.RocketPool.RETH: "rETH",
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by scripts/record-pinned-addresses.sh --chain anvil --staking-reads. Do not edit.\n")
	fmt.Fprintf(&b, "# Each line is one eth_call that internal/chain/quote/stake.go makes, on a local Anvil reset to mainnet.\n")
	fmt.Fprintf(&b, "chain 31337 (mainnet copy), block %d\n", head.Number)
	for _, c := range rc.calls {
		name := names[c.to]
		if name == "" {
			// The deposit settings contract is resolved through RocketStorage, not pinned.
			name = "rocketDAOProtocolSettingsDeposit"
		}
		arg := ""
		if len(c.arg) > 0 {
			arg = " 0x" + hex.EncodeToString(c.arg)
		}
		fmt.Fprintf(&b, "0x%s %s%s at %s %s -> 0x%s\n", hex.EncodeToString(c.selector[:]), stakingSignatures[c.selector], arg, name, c.to.Checksum(), hex.EncodeToString(c.out))
	}
	fmt.Fprintf(&b, "Lido staking paused: %t\n", paused)
	fmt.Fprintf(&b, "Lido current stake limit (wei): %s\n", limit)
	fmt.Fprintf(&b, "wstETH per stETH (18 decimals): %s\n", wstPerSt)
	fmt.Fprintf(&b, "Rocket Pool deposit pool: %s (equals the pinned address)\n", rocket.DepositPool.Checksum())
	fmt.Fprintf(&b, "Rocket Pool deposits enabled: %t\n", rocket.DepositEnabled)
	fmt.Fprintf(&b, "Rocket Pool minimum deposit (wei): %s\n", rocket.MinDeposit)
	fmt.Fprintf(&b, "Rocket Pool maximum deposit (wei): %s\n", rocket.MaxDeposit)
	fmt.Fprintf(&b, "Rocket Pool deposit fee (basis points, rounded up): %d\n", rocket.FeeBps)
	fmt.Fprintf(&b, "rETH exchange rate (18 decimals): %s\n", rocket.RETHRate)
	if err := os.MkdirAll(filepath.Dir(stakingReadsPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stakingReadsPath, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("read at block %d; wrote %s", head.Number, stakingReadsPath)
}
