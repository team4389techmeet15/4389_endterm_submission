//go:build darwin

package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/app"
)

func TestNativeURLAndBundleValidation(t *testing.T) {
	shell := newDarwinShell(loadAssetsFS())
	ctx := context.Background()

	// OpenExternalURL rejects non-https, empty host, userinfo, control chars, oversized, invalid UTF-8.
	badExternal := []string{
		"",
		"http://example.com",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"https:",
		"https:///only-path",
		"https://user:pass@example.com/path",
		"https://example.com/\nnewline",
		"https://example.com/" + strings.Repeat("a", 2050),
		"https://example.com/\xff\xfe",
	}
	for _, raw := range badExternal {
		if err := shell.OpenExternalURL(ctx, raw); err == nil {
			t.Fatalf("OpenExternalURL(%q) unexpectedly succeeded", raw)
		}
	}

	// OpenBridgeURL must run off the main thread and reject non-browser bundles and non-bridge URLs.
	badBridge := []struct {
		bundleID string
		url      string
	}{
		{"com.apple.Terminal", "http://127.0.0.1:42871/#token"},
		{"com.apple.TextEdit", "http://127.0.0.1:42871/#token"},
		{"nonexistent.bundle.id", "http://127.0.0.1:42871/#token"},
		{"\xff\xfe", "http://127.0.0.1:42871/#token"},
		{"com.apple.Safari", "http://127.0.0.1:42872/#token"},
		{"com.apple.Safari", "http://127.0.0.1:42871@evil.com/#token"},
		{"com.apple.Safari", "https://127.0.0.1:42871/#token"},
		{"com.apple.Safari", "http://localhost:42871/#token"},
		{"com.apple.Safari", "http://127.0.0.1:42871/\r\n"},
		{"com.apple.Safari", "http://127.0.0.1:42871/" + strings.Repeat("a", 2050)},
		{"com.apple.Safari", "http://127.0.0.1:42871/\xff"},
	}
	for _, tc := range badBridge {
		errCh := make(chan error, 1)
		go func() {
			errCh <- shell.OpenBridgeURL(ctx, tc.bundleID, tc.url)
		}()
		if err := <-errCh; err == nil {
			t.Fatalf("OpenBridgeURL(%q, %q) unexpectedly succeeded", tc.bundleID, tc.url)
		}
	}
}

func TestValidateScriptOrigin(t *testing.T) {
	// Production mode accepts strictly main-frame accesslayer://app port 0.
	if !validateOriginForTest(true, "accesslayer", "app", 0, false, 0) {
		t.Fatal("expected main-frame accesslayer://app:0 to be allowed")
	}

	rejected := []struct {
		name    string
		main    bool
		proto   string
		host    string
		port    int
		devMode bool
		devPort int
	}{
		{"child_frame", false, "accesslayer", "app", 0, false, 0},
		{"nonzero_port", true, "accesslayer", "app", 443, false, 0},
		{"wrong_host", true, "accesslayer", "evil", 0, false, 0},
		{"https_origin", true, "https", "example.com", 443, false, 0},
		{"file_origin", true, "file", "", 0, false, 0},
		{"loopback_in_prod", true, "http", "127.0.0.1", 5173, false, 5173},
		{"wrong_dev_port", true, "http", "127.0.0.1", 5174, true, 5173},
		{"dev_child_frame", false, "http", "127.0.0.1", 5173, true, 5173},
		{"dev_localhost_name", true, "http", "localhost", 5173, true, 5173},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if validateOriginForTest(tc.main, tc.proto, tc.host, tc.port, tc.devMode, tc.devPort) {
				t.Fatalf("expected %+v to be rejected", tc)
			}
		})
	}

	if !validateOriginForTest(true, "http", "127.0.0.1", 5173, true, 5173) {
		t.Fatal("expected explicit dev loopback origin to be allowed in dev mode")
	}
}

func TestNativePromptsAreSerializedAndHonorContext(t *testing.T) {
	shell := newDarwinShell(loadAssetsFS())
	if err := shell.acquirePrompt(context.Background()); err != nil {
		t.Fatal(err)
	}
	// While one dialog holds the slot, a second prompt waits and gives up with its context.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := shell.Confirm(ctx, app.ConfirmRequest{Title: "second"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second Confirm while a dialog is open: err=%v, want deadline exceeded", err)
	}
	if _, _, err := shell.ReadSecret(ctx, app.SecretPromptRequest{Title: "second"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second ReadSecret while a dialog is open: err=%v, want deadline exceeded", err)
	}
	shell.releasePrompt()
	if err := shell.acquirePrompt(context.Background()); err != nil {
		t.Fatalf("slot not released: %v", err)
	}
}
