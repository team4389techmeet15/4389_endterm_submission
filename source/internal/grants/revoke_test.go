package grants

import (
	"testing"
	"time"

	"accesslayer/internal/chain/build"
)

func TestGrantStatusFromChain(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	vg := VerifiedGrant{Grant: build.Grant{Start: 1, Expiry: uint64(now.Unix()) + 3600}}
	expired := VerifiedGrant{Grant: build.Grant{Start: 1, Expiry: uint64(now.Unix())}}
	live := OnchainState{SmartAccount: true, NonceMatches: true, HasAvailable: true}
	for _, tc := range []struct {
		name    string
		vg      VerifiedGrant
		st      OnchainState
		pending bool
		want    GrantStatus
	}{
		{"usable", vg, live, false, StatusActive},
		{"disabled on chain", vg, OnchainState{SmartAccount: true, Disabled: true, NonceMatches: true}, false, StatusRevoked},
		{"disabled while a revoke is pending", vg, OnchainState{SmartAccount: true, Disabled: true, NonceMatches: true}, true, StatusRevoked},
		{"owner nonce moved", vg, OnchainState{SmartAccount: true, NonceMatches: false, HasAvailable: true}, false, StatusRevoked},
		{"revoke pending, still enabled", vg, live, true, StatusRevokePending},
		{"revoke pending, owner not delegated", vg, OnchainState{NonceMatches: true}, true, StatusRevokePending},
		{"owner not delegated", vg, OnchainState{NonceMatches: true}, false, StatusOwnerNotDelegated},
		{"expired", expired, live, false, StatusExpired},
		{"expired and owner not delegated", expired, OnchainState{NonceMatches: true}, false, StatusOwnerNotDelegated},
	} {
		if got := StatusOf(tc.vg, tc.st, tc.pending, now); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
