package store

import (
	"testing"
)

// A rename that a previous matcher could not prove stays in the reconcile list, so a
// later pass with a better proof can confirm it and settle the local vault name.
func TestMorphoMismatchIsRecheckedAndCanConfirm(t *testing.T) {
	s, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	owner := "0x3884d7c9bA39C00CE28b5F8bD26102Cd057fB9E4"
	a := MorphoAction{
		Operation: "op_rename", Owner: owner, Action: "vault_rename", TargetKey: "my-person-2",
		Target: "0x71c31bEdb4094Ef690e509f72BeBf46B28237726", Asset: "USDC", Amount: "0",
		Status: "submitted", Calldata: "0xc47f0027", CreatedMs: 1,
	}
	if err := s.BeginMorpho(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.FinalizeMorpho(ctx, a.Operation, "transaction_mismatch"); err != nil {
		t.Fatal(err)
	}
	pending, err := s.MorphoActions(ctx, owner, true)
	if err != nil || len(pending) != 1 || pending[0].Status != "transaction_mismatch" {
		t.Fatalf("mismatch not rechecked: %+v, %v", pending, err)
	}

	if err := s.FinalizeMorpho(ctx, a.Operation, "confirmed"); err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.MorphoActions(ctx, owner, true); len(pending) != 0 {
		t.Fatalf("a confirmed action stayed in the reconcile list: %+v", pending)
	}
	all, err := s.MorphoActions(ctx, owner, false)
	if err != nil || len(all) != 1 || all[0].Status != "confirmed" {
		t.Fatalf("confirmed action: %+v, %v", all, err)
	}
	// A later pass never rewrites a settled row.
	if err := s.FinalizeMorpho(ctx, a.Operation, "reverted"); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.MorphoActions(ctx, owner, false); len(all) != 1 || all[0].Status != "confirmed" {
		t.Fatalf("a settled row was rewritten: %+v", all)
	}
}
