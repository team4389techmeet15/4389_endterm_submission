package app

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
)

// dropRailgunRows deletes every wallet row of the test database, as losing the database does.
func dropRailgunRows(t *testing.T, h *testHarness) {
	t.Helper()
	u := url.URL{Scheme: "file", Path: h.store.DBPath(), RawQuery: "_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `DELETE FROM railgun_wallets`); err != nil {
		t.Fatal(err)
	}
}

func pruneOrphans(t *testing.T, h *testHarness) {
	t.Helper()
	ctx := context.Background()
	if _, err := secrets.NewCoordinator(h.store.Locker(), h.secrets).PruneOrphans(ctx, func() (map[string]struct{}, error) {
		return h.store.ReferencedSecretRefs(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}

func railgunPhrase(t *testing.T, h *testHarness, ref string) []byte {
	t.Helper()
	sec, err := h.secrets.Get(context.Background(), ref)
	if err != nil {
		t.Fatalf("phrase %s: %v", ref, err)
	}
	defer sec.Zero()
	return sec.Bytes()
}

// The phrase outlives its row: after the row is lost and the orphan sweep runs, turning
// private payments back on, or Create, brings back the same wallet, never a new phrase.
func TestRailgunPhraseSurvivesLostRow(t *testing.T) {
	f := newRailgunFixture(t)
	ctx := context.Background()
	if _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	first, err := f.h.store.GetRailgunWallet(ctx, uint64(core.Sepolia), f.owner.Checksum())
	if err != nil || !secrets.IsKeptID(first.SecretRef) {
		t.Fatalf("wallet %+v, %v", first, err)
	}
	phrase := railgunPhrase(t, f.h, first.SecretRef)

	for name, bringBack := range map[string]func() (RailgunWalletView, error){
		"turn on": func() (RailgunWalletView, error) {
			if _, err := f.h.api.SetRailgunEnabled(ctx, RailgunEnabledRequest{Enabled: false}); err != nil {
				return RailgunWalletView{}, err
			}
			return f.h.api.SetRailgunEnabled(ctx, RailgunEnabledRequest{Enabled: true})
		},
		"create": func() (RailgunWalletView, error) { return f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}) },
	} {
		dropRailgunRows(t, f.h)
		pruneOrphans(t, f.h)
		confirms := len(f.h.prompter.confirms())
		view, err := bringBack()
		if err != nil || !view.Exists {
			t.Fatalf("%s: %+v, %v", name, view, err)
		}
		got, err := f.h.store.GetRailgunWallet(ctx, uint64(core.Sepolia), f.owner.Checksum())
		if err != nil || got.ViewingPublicKey != first.ViewingPublicKey || got.SecretRef != first.SecretRef {
			t.Fatalf("%s: restored %+v, want viewing key %s", name, got, first.ViewingPublicKey)
		}
		if !bytes.Equal(railgunPhrase(t, f.h, got.SecretRef), phrase) {
			t.Fatalf("%s: phrase changed", name)
		}
		for _, c := range f.h.prompter.confirms()[confirms:] {
			if strings.Contains(c.Title, "Create a Railgun") || strings.Contains(c.Title, "recovery phrase") {
				t.Fatalf("%s: asked %q, a new phrase was offered", name, c.Title)
			}
		}
	}
}

// A wallet saved under the legacy Keychain name moves to the kept name on the next read,
// so a later sweep cannot delete its phrase.
func TestRailgunLegacyPhraseMovesToKeptName(t *testing.T) {
	f := newRailgunFixture(t)
	ctx := context.Background()
	if _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	keep, legacy := railgunSecretRef(core.Sepolia, f.owner), railgunLegacyRef(core.Sepolia, f.owner)
	phrase := railgunPhrase(t, f.h, keep)
	if err := f.h.secrets.Put(ctx, legacy, secrets.New(bytes.Clone(phrase))); err != nil {
		t.Fatal(err)
	}
	if err := f.h.store.SetRailgunSecretRef(ctx, uint64(core.Sepolia), f.owner.Checksum(), legacy); err != nil {
		t.Fatal(err)
	}
	if err := f.h.secrets.Delete(ctx, keep); err != nil {
		t.Fatal(err)
	}

	if view, err := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{}); err != nil || !view.Exists {
		t.Fatalf("read: %+v, %v", view, err)
	}
	w, err := f.h.store.GetRailgunWallet(ctx, uint64(core.Sepolia), f.owner.Checksum())
	if err != nil || w.SecretRef != keep {
		t.Fatalf("row %+v, %v", w, err)
	}
	pruneOrphans(t, f.h)
	if !bytes.Equal(railgunPhrase(t, f.h, keep), phrase) {
		t.Fatal("phrase changed in the move")
	}
	if _, err := f.h.secrets.Get(ctx, legacy); err == nil {
		t.Fatal("legacy item kept after the sweep")
	}
	dropRailgunRows(t, f.h)
	pruneOrphans(t, f.h)
	if _, err := f.h.secrets.Get(ctx, keep); err != nil {
		t.Fatalf("kept phrase swept: %v", err)
	}
}

// NewID never collides with a kept ID, and KeptID is valid and stable.
func TestKeptIDsAreValidAndDistinct(t *testing.T) {
	id := secrets.KeptID("railgun-wallet:1:0xabc")
	if err := secrets.ValidateID(id); err != nil || !secrets.IsKeptID(id) || id != secrets.KeptID("railgun-wallet:1:0xabc") {
		t.Fatalf("kept id %q: %v", id, err)
	}
	for range 1000 {
		if r, err := secrets.NewID(); err != nil || secrets.IsKeptID(r) {
			t.Fatalf("random id %q: %v", r, err)
		}
	}
}
