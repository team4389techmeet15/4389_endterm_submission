//go:build live

package ens_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"accesslayer/internal/chain/ens"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
)

type liveJournal struct{}

func (liveJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (liveJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// TestENSLive resolves a name on the local Anvil in AL_LIVE_COPY_ANVIL_URL, a loopback node
// on chain 31337 that copies mainnet at the pinned block. AL_LIVE_ENS_NAME names an ASCII
// .eth name that has an address at that block. The test talks to that node only.
func TestENSLive(t *testing.T) {
	url, name := os.Getenv("AL_LIVE_COPY_ANVIL_URL"), os.Getenv("AL_LIVE_ENS_NAME")
	if url == "" || name == "" {
		t.Skip("AL_LIVE_COPY_ANVIL_URL and AL_LIVE_ENS_NAME name no local mainnet copy and name")
	}
	ep, err := egress.NewRPCEndpoint(egress.RPCEndpointConfig{RawURL: url, DestinationLabel: "live copy", Journal: liveJournal{}})
	if err != nil || ep.Class() != egress.ClassLoopbackHTTP {
		t.Fatalf("AL_LIVE_COPY_ANVIL_URL must be a loopback URL: %v", err)
	}
	t.Cleanup(ep.Close)
	client, err := rpc.New(ep)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := read.NewReader(client, core.Anvil, read.ProfileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	protocols, err := registry.LoadProtocols(core.Anvil)
	if err != nil {
		t.Fatal(err)
	}
	normalized, err := ens.Normalize(name)
	if err != nil {
		t.Fatal(err)
	}
	var first, second ens.Result
	if _, err := reader.RunPass(t.Context(), func(ctx context.Context, pass *read.ReadPass) error {
		if first, err = ens.Resolve(ctx, pass, protocols.ENSUniversalResolver, normalized); err != nil {
			return err
		}
		second, err = ens.Resolve(ctx, pass, protocols.ENSUniversalResolver, normalized)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if first.Address.IsZero() || first != second {
		t.Fatalf("%s resolved to %+v, then %+v", normalized, first, second)
	}
	t.Logf("%s resolves to %s, points back: %v", normalized, first.Address.Checksum(), first.PointsBack)
	if _, err := reader.RunPass(t.Context(), func(ctx context.Context, pass *read.ReadPass) error {
		_, err := ens.Resolve(ctx, pass, protocols.ENSUniversalResolver, "no-such-name-for-the-live-test-0123456789.eth")
		return err
	}); !errors.Is(err, ens.ErrNoAddress) {
		t.Fatalf("an unregistered name: %v", err)
	}
}
