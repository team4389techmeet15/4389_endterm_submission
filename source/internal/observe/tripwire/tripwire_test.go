package tripwire

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A phrase counts only inside one unit; the other detectors read the whole file too.
func TestCheckUnits(t *testing.T) {
	phrase := "test test test test test test test test test test test junk"
	var trip *Error
	if err := Check(phrase, []string{phrase}); !errors.As(err, &trip) || !slices.Contains(trip.Kinds, "seed_phrase") {
		t.Fatalf("a phrase in one unit: %v", err)
	}
	words := strings.Fields(phrase)
	if err := Check(phrase, words); err != nil {
		t.Fatalf("one list word in each unit: %v", err)
	}
	addr := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	if err := Check("owner: "+addr, nil); !errors.As(err, &trip) || strings.Contains(err.Error(), addr) {
		t.Fatalf("an address with no units: %v", err)
	}
}

// A run of 64 or more hex digits is a hit whatever its label: a full config hash after the
// word "hash", which the key detector lets through, or a run in any letter case.
func TestCheckLongHex(t *testing.T) {
	hex64 := strings.Repeat("0123456789abcdef", 4)
	if err := Check(`config_hash: "`+hex64[:62]+`"`, nil); err != nil {
		t.Fatalf("62 hex digits after the word hash: %v", err)
	}
	// A 63-hex value is a valid secp256k1 private key (leading zero omitted) and must be caught even after "hash".
	var trip63 *Error
	if err := Check(`config_hash: "`+hex64[:63]+`"`, nil); !errors.As(err, &trip63) || !slices.Contains(trip63.Kinds, "unclear_hex") {
		t.Fatalf("63 hex digits after the word hash should trigger unclear_hex, got: %v", err)
	}
	// Obfuscated payment card credentials must also be blocked from exports.
	var tripCard *Error
	if err := Check("card 4111\u200b1111 1111 1111", nil); !errors.As(err, &tripCard) || !slices.Contains(tripCard.Kinds, "card_credential") {
		t.Fatalf("zero-width obfuscated card should trigger card_credential, got: %v", err)
	}
	for name, file := range map[string]string{
		"64 digits after hash": `config_hash: "` + hex64 + `"`,
		"mixed case":           `config_hash: "` + strings.ToUpper(hex64[:32]) + hex64[32:] + `"`,
		"a longer run":         "hash " + hex64 + "abc",
		"inside a word":        "request_digest=x" + hex64 + "y",
	} {
		var trip *Error
		if err := Check(file, nil); !errors.As(err, &trip) || !slices.Contains(trip.Kinds, KindLongHex) || strings.Contains(err.Error(), hex64) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Write never writes a database or one of its sidecar files, whatever the letter case or a
// link in between.
func TestWriteProtectsDatabases(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "state.db")
	if err := os.WriteFile(db, []byte("database"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	o := Options{Force: true, Databases: []string{db}}
	for _, p := range []string{db, db + "-wal", db + "-shm", db + "-journal", filepath.Join(dir, "state.lock"), filepath.Join(dir, "State.DB"), filepath.Join(link, "state.db-wal")} {
		if err := Write(p, []byte("page"), nil, o); !errors.Is(err, ErrProtected) {
			t.Fatalf("%s: %v", filepath.Base(p), err)
		}
	}
	if b, _ := os.ReadFile(db); string(b) != "database" {
		t.Fatal("the database changed")
	}
	out := filepath.Join(dir, "out.txt")
	if err := Write(out, []byte("one"), nil, Options{Databases: []string{db}}); err != nil {
		t.Fatal(err)
	}
	if err := Write(out, []byte("two"), nil, Options{Databases: []string{db}}); !errors.Is(err, ErrExists) {
		t.Fatalf("over a file without Force: %v", err)
	}
	if err := Write(out, []byte("two"), nil, o); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, []byte("x"), nil, Options{Force: true}); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("over a directory: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("%d entries, want the database and the output", len(entries))
	}
}
