//go:build darwin

package main

import (
	"strings"
	"testing"
)

// The host derives the same path from the user's home folder
// (cmd/helperhost/paths.go), and sun_path holds 103 bytes and a NUL.
func TestSocketPathFitsLongUserNames(t *testing.T) {
	container := func(user string) string {
		return "/Users/" + user + "/Library/Containers/org.accesslayer.desktop/Data"
	}
	long := container(strings.Repeat("a", 32))
	got, err := helperHostSocketPath(long)
	if err != nil {
		t.Fatalf("32-character user name: %v", err)
	}
	if got != long+"/tmp/hh.sock" {
		t.Fatalf("socket path = %q, want %q", got, long+"/tmp/hh.sock")
	}
	if len(got) > 103 {
		t.Fatalf("socket path is %d bytes, over 103", len(got))
	}
	if _, err := helperHostSocketPath(container(strings.Repeat("a", 60))); err == nil {
		t.Fatal("a 60-character user name gave a socket path past 103 bytes without an error")
	}
	if _, err := helperHostSocketPath("Library/Containers/org.accesslayer.desktop/Data"); err == nil {
		t.Fatal("a relative container path was accepted")
	}
}
