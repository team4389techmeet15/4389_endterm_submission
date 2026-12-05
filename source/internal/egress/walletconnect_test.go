package egress

import (
	"context"
	"errors"
	"testing"
)

// The walletconnect purpose reaches only the relay: no RPC handle takes it, and a project
// ID that is not 32 hex digits never reaches the URL.
func TestWalletConnectPurposeIsRelayOnly(t *testing.T) {
	j := failingJournal{err: errors.New("unused")}
	if _, err := NewRPCEndpointWithPurpose(RPCEndpointConfig{RawURL: "https://example.org", Journal: j}, PurposeWalletConnect); !errors.Is(err, ErrInvalidPurpose) {
		t.Fatalf("rpc handle with the walletconnect purpose: %v", err)
	}
	for _, id := range []string{"", "abc", "0123456789ABCDEF0123456789abcdef", "0123456789abcdef0123456789abcdef&x=1"} {
		if _, err := DialWalletConnectRelay(context.Background(), WalletConnectRelayConfig{Journal: j, ProjectID: id, Auth: "t"}); !errors.Is(err, ErrInvalidURL) {
			t.Fatalf("project id %q: %v", id, err)
		}
	}
	if !ValidWalletConnectProjectID("0123456789abcdef0123456789abcdef") {
		t.Fatal("a valid project id was refused")
	}
	if !PurposeWalletConnect.Valid() {
		t.Fatal("the purpose is not valid")
	}
}
