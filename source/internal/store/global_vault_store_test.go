package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"accesslayer/internal/core"
)

func TestGlobalEntitiesCRUDAndContactSync(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// 1. Standing global amount (ent_a*).
	rent := GlobalEntity{
		ID:             "ent_a_rent01",
		Kind:           GlobalKindAmount,
		Label:          "monthly rent",
		LabelKey:       "monthly rent",
		CanonicalValue: "1200 USDC",
		MetaJSON:       `{"asset":"USDC","decimals":6,"base_units":"1200000000","origin":"standing"}`,
		Source:         GlobalSourceMemory,
		ConfirmedAtMs:  1000,
		CreatedAtMs:    1000,
		UpdatedAtMs:    1000,
	}
	if err := s.UpsertGlobalEntity(ctx, rent); err != nil {
		t.Fatalf("UpsertGlobalEntity(amount): %v", err)
	}
	gotRent, err := s.GetGlobalEntity(ctx, rent.ID)
	if err != nil {
		t.Fatalf("GetGlobalEntity(amount): %v", err)
	}
	if gotRent != rent {
		t.Fatalf("got %+v, want %+v", gotRent, rent)
	}

	// 2. Contact AddContact/DeleteContact atomically synchronizes global_entities.
	momAddr := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	if err := s.AddContact(ctx, Contact{
		ID:            "c-mom",
		Label:         "Mom",
		LabelKey:      "mom",
		Address:       momAddr,
		ConfirmedAtMs: 2000,
		CreatedAtMs:   2000,
		Source:        "settings",
	}); err != nil {
		t.Fatalf("AddContact: %v", err)
	}
	entMom, err := s.GetGlobalEntityByAddress(ctx, momAddr)
	if err != nil {
		t.Fatalf("GetGlobalEntityByAddress: %v", err)
	}
	if entMom.ID != GlobalContactEntityID("c-mom") || entMom.Kind != GlobalKindContact || entMom.GenericRole != "mom" {
		t.Fatalf("synced contact global entity = %+v", entMom)
	}

	// 3. Wallet sync creates ent_w_* entity.
	walletAddr, err := core.ParseAddress("0x71C7656EC7ab88b098defB751B7401B5f6d8976F")
	if err != nil {
		t.Fatal(err)
	}
	entW, err := s.SyncWalletEntity(ctx, walletAddr, 3000)
	if err != nil {
		t.Fatalf("SyncWalletEntity: %v", err)
	}
	if entW.Kind != GlobalKindWallet || entW.CanonicalValue != walletAddr.Checksum() {
		t.Fatalf("wallet entity = %+v", entW)
	}

	// 4. List by kind and all.
	all, err := s.ListGlobalEntities(ctx, "")
	if err != nil || len(all) != 3 {
		t.Fatalf("ListGlobalEntities('') = %+v, %v", all, err)
	}
	amounts, err := s.ListGlobalEntities(ctx, GlobalKindAmount)
	if err != nil || len(amounts) != 1 || amounts[0].ID != rent.ID {
		t.Fatalf("ListGlobalEntities(amount) = %+v, %v", amounts, err)
	}

	// 5. DeleteContact removes the synced contact from global_entities too.
	if err := s.DeleteContact(ctx, "c-mom"); err != nil {
		t.Fatalf("DeleteContact: %v", err)
	}
	if _, err := s.GetGlobalEntityByAddress(ctx, momAddr); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DeleteContact, got %v", err)
	}

	// 6. Validation rejects bad IDs, bad generic_role, and invalid meta_json.
	for name, bad := range map[string]GlobalEntity{
		"bad id": {
			ID: "bad", Kind: GlobalKindAmount, Label: "x", LabelKey: "x",
			CanonicalValue: "1 ETH", Source: GlobalSourceMemory, ConfirmedAtMs: 1, CreatedAtMs: 1,
		},
		"bad role": {
			ID: "ent_c_000001", Kind: GlobalKindContact, Label: "Bob", LabelKey: "bob",
			CanonicalValue: momAddr, GenericRole: "stranger_not_allowed", Source: GlobalSourceSettings, ConfirmedAtMs: 1, CreatedAtMs: 1,
		},
		"bad json": {
			ID: "ent_a_000002", Kind: GlobalKindAmount, Label: "x", LabelKey: "x",
			CanonicalValue: "1 ETH", MetaJSON: "{bad", Source: GlobalSourceMemory, ConfirmedAtMs: 1, CreatedAtMs: 1,
		},
	} {
		if err := s.UpsertGlobalEntity(ctx, bad); !errors.Is(err, ErrInvalidGlobalEntity) {
			t.Errorf("%s: UpsertGlobalEntity = %v, want ErrInvalidGlobalEntity", name, err)
		}
	}
}
