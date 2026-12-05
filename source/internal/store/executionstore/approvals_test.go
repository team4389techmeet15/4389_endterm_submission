package executionstore

import (
	"context"
	"errors"
	"slices"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/store"
)

func TestApprovalScanRoundTrip(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	owner, token := core.Address{0x12}, core.Address{0x34}
	if _, err := st.GetApprovalScan(ctx, core.Sepolia, owner, token); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("scan before any save = %v, want ErrNotFound", err)
	}
	first := ApprovalScan{ChainID: core.Sepolia, Owner: owner, Token: token, FromBlock: 900, ToBlock: 1000}
	if err := st.SaveApprovalScan(ctx, first, []core.Address{{0x99}, {0x56}}, 1); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetApprovalScan(ctx, core.Sepolia, owner, token)
	if err != nil || got != first {
		t.Fatalf("scan = %+v %v, want %+v", got, err, first)
	}
	// The next pass widens the cursor and adds one new spender and one known spender.
	second := ApprovalScan{ChainID: core.Sepolia, Owner: owner, Token: token, FromBlock: 800, ToBlock: 1100}
	if err := st.SaveApprovalScan(ctx, second, []core.Address{{0x56}, {0x78}}, 2); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetApprovalScan(ctx, core.Sepolia, owner, token); err != nil || got != second {
		t.Fatalf("scan after the second pass = %+v %v", got, err)
	}
	spenders, err := st.ListApprovalSpenders(ctx, core.Sepolia, owner, token)
	want := []core.Address{{0x56}, {0x78}, {0x99}}
	if err != nil || !slices.Equal(spenders, want) {
		t.Fatalf("spenders = %v %v, want %v", spenders, err, want)
	}
	// Scans are separate per chain, owner and token.
	if s, err := st.ListApprovalSpenders(ctx, core.Anvil, owner, token); err != nil || len(s) != 0 {
		t.Fatalf("spenders on another chain = %v %v", s, err)
	}
	if s, err := st.ListApprovalSpenders(ctx, core.Sepolia, owner, core.Address{0x35}); err != nil || len(s) != 0 {
		t.Fatalf("spenders of another token = %v %v", s, err)
	}

	for name, bad := range map[string]ApprovalScan{
		"mainnet":    {ChainID: 1, Owner: owner, Token: token, FromBlock: 1, ToBlock: 2},
		"zero owner": {ChainID: core.Sepolia, Token: token, FromBlock: 1, ToBlock: 2},
		"zero token": {ChainID: core.Sepolia, Owner: owner, FromBlock: 1, ToBlock: 2},
		"reversed":   {ChainID: core.Sepolia, Owner: owner, Token: token, FromBlock: 3, ToBlock: 2},
		"too high":   {ChainID: core.Sepolia, Owner: owner, Token: token, FromBlock: 1, ToBlock: 1 << 63},
	} {
		if err := st.SaveApprovalScan(ctx, bad, nil, 3); !errors.Is(err, ErrInvalidApprovalScan) {
			t.Errorf("%s: SaveApprovalScan = %v, want ErrInvalidApprovalScan", name, err)
		}
	}
	if err := st.SaveApprovalScan(ctx, second, []core.Address{{}}, 3); !errors.Is(err, ErrInvalidApprovalScan) {
		t.Fatalf("zero spender = %v, want ErrInvalidApprovalScan", err)
	}
}

// The any-token cursor (DA-146) round-trips with its pairs, keeps a pair once, and refuses a
// cursor that names a token.
func TestOwnerApprovalScanRoundTrip(t *testing.T) {
	s := openConfigStore(t)
	ctx := t.Context()
	owner, token, spender := core.Address{0x0a}, core.Address{0x7e}, core.Address{0x51}
	if _, err := s.GetOwnerApprovalScan(ctx, core.Sepolia, owner); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("empty: %v", err)
	}
	scan := ApprovalScan{ChainID: core.Sepolia, Owner: owner, FromBlock: 50, ToBlock: 100}
	pair := OwnerApproval{Token: token, Spender: spender}
	for range 2 {
		if err := s.SaveOwnerApprovalScan(ctx, scan, []OwnerApproval{pair}, 1); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.GetOwnerApprovalScan(ctx, core.Sepolia, owner); err != nil || got != scan {
		t.Fatalf("cursor = %+v, %v", got, err)
	}
	if got, err := s.ListOwnerApprovals(ctx, core.Sepolia, owner); err != nil || len(got) != 1 || got[0] != pair {
		t.Fatalf("pairs = %+v, %v", got, err)
	}
	named := scan
	named.Token = token
	if err := s.SaveOwnerApprovalScan(ctx, named, nil, 1); !errors.Is(err, ErrInvalidApprovalScan) {
		t.Fatalf("a cursor with a token: %v", err)
	}
}

// A walk of an owner's transactions (DA-148) round-trips with its approvals, keeps an
// approval once, and refuses a walk whose nonces or blocks run backwards.
func TestNonceWalkRoundTrip(t *testing.T) {
	s := openConfigStore(t)
	ctx := t.Context()
	owner := core.Address{0x0a}
	if _, err := s.GetNonceWalk(ctx, core.Sepolia, owner); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("empty: %v", err)
	}
	w := NonceWalk{ChainID: core.Sepolia, Owner: owner, Low: 2, LowBlock: 100, Top: 5, TopBlock: 300}
	found := []WalkApproval{{Token: core.Address{0x7e}, Spender: core.Address{0x51}, Block: 200}}
	for range 2 {
		if err := s.SaveNonceWalk(ctx, w, found, 1); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.GetNonceWalk(ctx, core.Sepolia, owner); err != nil || got != w {
		t.Fatalf("walk = %+v, %v", got, err)
	}
	if got, err := s.ListWalkApprovals(ctx, core.Sepolia, owner); err != nil || len(got) != 1 || got[0] != (OwnerApproval{Token: core.Address{0x7e}, Spender: core.Address{0x51}}) {
		t.Fatalf("approvals = %+v, %v", got, err)
	}
	bad := w
	bad.Low = 6
	if err := s.SaveNonceWalk(ctx, bad, nil, 1); !errors.Is(err, ErrInvalidApprovalScan) {
		t.Fatalf("low above top: %v", err)
	}
}
