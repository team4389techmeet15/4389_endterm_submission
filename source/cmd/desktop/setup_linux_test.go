//go:build linux && !devserver

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadPrivateFileChecks(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok := write("setup.json", "{}", 0o644)
	if _, err := readPrivateFile(ok, 64, false); err != nil {
		t.Fatalf("a 0644 setup file was refused: %v", err)
	}
	if _, err := readPrivateFile(write("writable.json", "{}", 0o666), 64, false); err == nil {
		t.Fatal("a file that other users can write was accepted")
	}
	if _, err := readPrivateFile(ok, 64, true); err == nil {
		t.Fatal("a secret file that other users can read was accepted")
	}
	if _, err := readPrivateFile(write("token", "ab", 0o600), 64, true); err != nil {
		t.Fatalf("a 0600 token file was refused: %v", err)
	}
	if _, err := readPrivateFile(write("big", strings.Repeat("a", 65), 0o600), 64, true); err == nil {
		t.Fatal("an oversized file was accepted")
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(ok, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateFile(link, 64, false); err == nil {
		t.Fatal("a symbolic link was followed")
	}
	if _, err := readPrivateFile(dir, 64, false); err == nil {
		t.Fatal("a directory was accepted")
	}
}

func TestSetupFilePathFollowsXDG(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	if p, _ := setupFilePath(); p != "/cfg/verity/setup.json" {
		t.Fatalf("setup path = %q", p)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative")
	home, _ := os.UserHomeDir()
	if p, _ := setupFilePath(); p != filepath.Join(home, ".config", "verity", "setup.json") {
		t.Fatalf("setup path with a relative XDG_CONFIG_HOME = %q", p)
	}
}
