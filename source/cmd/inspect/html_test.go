package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const cspMeta = `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'">`

// Every page holds the CSP meta tag and no script, URL, src attribute, @import or url(.
func TestHTMLHasNoScriptURLOrRemoteAsset(t *testing.T) {
	dir := t.TempDir()
	turns := []struct{ db, name string }{
		{fixtures.main, "clean"}, {fixtures.main, "invalid"}, {fixtures.main, "page"}, {fixtures.main, "explain"}, {fixtures.main, "repeat"},
		{fixtures.main, "provider"}, {fixtures.main, "budget"}, {fixtures.main, "old"}, {fixtures.main, "running"}, {fixtures.main, "unverified"},
		{fixtures.planted, "planted"}, {fixtures.large, "many_calls"},
	}
	for _, tc := range turns {
		path := filepath.Join(dir, tc.name+".html")
		stdout, stderr, code := runCLI(t, nil, "show", id("turn_", tc.name), "--db", tc.db, "--html", path, "--json")
		if code != exitOK {
			t.Fatalf("%s: exit %d: %s%s", tc.name, code, stdout, stderr)
		}
		var w written
		if err := json.Unmarshal(stdout, &w); err != nil || w.Kind != "html_written" || w.TurnID != id("turn_", tc.name) {
			t.Fatalf("%s: confirmation %s", tc.name, stdout)
		}
		page := mustRead(t, path)
		if w.Bytes != len(page) {
			t.Fatalf("%s: confirmed %d bytes, wrote %d", tc.name, w.Bytes, len(page))
		}
		if !bytes.Contains(page, []byte(cspMeta)) {
			t.Errorf("%s: no CSP meta tag", tc.name)
		}
		lower := strings.ToLower(string(page))
		for _, banned := range []string{"<script", "http:", "https:", "src=", "@import", "url(", "javascript:", "<link", "<img", "<iframe", "<object", "<embed"} {
			if strings.Contains(lower, banned) {
				t.Errorf("%s: the page holds %q", tc.name, banned)
			}
		}
		if !strings.HasPrefix(lower, "<!doctype html>") || !strings.Contains(lower, "<details") && tc.name != "running" {
			t.Errorf("%s: not a page of details elements", tc.name)
		}
	}
}

// A page in which the detectors find a secret is not written, and the command exits 3.
func TestHTMLTripwireRefusesTheWrite(t *testing.T) {
	p := newPlanted()
	cases := map[string]string{
		"api key":     p.apiKey,
		"private key": "private key " + p.privateKey,
		"address":     p.address,
		"seed phrase": p.seed,
	}
	for name, value := range cases {
		db := copyDB(t, fixtures.main)
		rewrite(t, db, `UPDATE turn_diagnostics SET profile_name = '`+value+`' WHERE turn_id = '`+id("turn_", "clean")+`'`)
		dir := t.TempDir()
		path := filepath.Join(dir, "out.html")
		stdout, _, code := runCLI(t, nil, "show", id("turn_", "clean"), "--db", db, "--html", path, "--json")
		if code != exitTripwire {
			t.Fatalf("%s: exit %d, want 3: %s", name, code, stdout)
		}
		var e errorObject
		if err := json.Unmarshal(stdout, &e); err != nil || e.Code != errTripwire {
			t.Fatalf("%s: error %s", name, stdout)
		}
		assertNoNeedle(t, name+" error", stdout, value)
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("%s: the refused write left %d files", name, len(entries))
		}
		if _, stderr, code := runCLI(t, nil, "show", id("turn_", "clean"), "--db", db, "--html", path); code != exitTripwire || !bytes.Contains(stderr, []byte("privacy tripwire")) {
			t.Fatalf("%s: text mode exit %d: %s", name, code, stderr)
		}
	}
}

// --html replaces a regular file only with --force, and nothing else even with it.
func TestHTMLNeverReplacesAPathThatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir()
	turnID := id("turn_", "clean")
	regular := filepath.Join(dir, "old.html")
	if err := os.WriteFile(regular, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, code := runCLI(t, nil, "show", turnID, "--db", fixtures.main, "--html", regular); code != exitError || string(mustRead(t, regular)) != "old" {
		t.Fatalf("over a regular file without --force: exit %d", code)
	}
	if _, _, code := runCLI(t, nil, "show", turnID, "--db", fixtures.main, "--html", regular, "--force"); code != exitOK {
		t.Fatalf("over a regular file with --force: exit %d", code)
	}
	if b := mustRead(t, regular); !bytes.HasPrefix(b, []byte("<!doctype html>")) {
		t.Fatal("the regular file was not replaced")
	}

	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.html")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"symlink": link, "directory": sub} {
		stdout, _, code := runCLI(t, nil, "show", turnID, "--db", fixtures.main, "--html", path, "--json", "--force")
		var e errorObject
		if code != exitError || json.Unmarshal(stdout, &e) != nil || e.Code != errNotRegular {
			t.Fatalf("%s: exit %d %s", name, code, stdout)
		}
	}
	if b := mustRead(t, target); string(b) != "keep" {
		t.Fatal("the symlink target changed")
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink was replaced")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 4 {
		t.Fatalf("the directory holds %d entries, want 4 (no temporary file left)", len(entries))
	}
}
