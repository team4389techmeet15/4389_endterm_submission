package app

import (
	"errors"
	"testing"

	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// Design 4.4: these four changes lower privacy, so each needs a native dialog that names it. A
// declined dialog changes nothing and returns canceled. No other change shows a dialog.

// expectDialog checks that exactly one dialog opened since before and that its title names the change.
func expectDialog(t *testing.T, h *testHarness, before int, title string) {
	t.Helper()
	if got := confirmCount(h.prompter) - before; got != 1 {
		t.Fatalf("%d dialogs opened, want 1 titled %q", got, title)
	}
	if req := h.prompter.lastConfirm(); req.Title != title || req.Message == "" {
		t.Fatalf("dialog = %+v, want title %q and a message", req, title)
	}
}

func expectCanceled(t *testing.T, err error) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "canceled" {
		t.Fatalf("err = %v, want code canceled", err)
	}
}

func storedTor(t *testing.T, h *testHarness) (store.ServiceMode, string) {
	t.Helper()
	st, err := h.store.GetSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return st.TorMode, st.TorSOCKSAddr
}

func TestTorOffNeedsApproval(t *testing.T) {
	for _, from := range []struct {
		mode store.ServiceMode
		addr string
	}{
		{store.ModeIncluded, ""},
		{store.ModeOwn, "127.0.0.1:9050"},
	} {
		t.Run(string(from.mode), func(t *testing.T) {
			ctx := t.Context()
			h := newTestHarness(t)
			host, _ := withFakeHelperHost(t, h)
			setTorMode(t, h, from.mode, from.addr)
			req := SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOff}

			h.prompter.confirmAllow = false
			before := confirmCount(h.prompter)
			_, err := h.api.SetServiceMode(ctx, req)
			expectCanceled(t, err)
			expectDialog(t, h, before, "Turn off Tor?")
			if mode, addr := storedTor(t, h); mode != from.mode || addr != from.addr {
				t.Fatalf("a declined dialog left Tor %q at %q, want %q at %q", mode, addr, from.mode, from.addr)
			}
			if _, ok := lastApply(host, ServiceTor); ok {
				t.Fatal("a declined dialog reached the helper host")
			}

			h.prompter.confirmAllow = true
			before = confirmCount(h.prompter)
			if _, err := h.api.SetServiceMode(ctx, req); err != nil {
				t.Fatal(err)
			}
			expectDialog(t, h, before, "Turn off Tor?")
			if mode, _ := storedTor(t, h); mode != store.ModeOff {
				t.Fatalf("an approved dialog left Tor %q, want off", mode)
			}
		})
	}
}

func TestBundledTorToOwnNeedsApproval(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")

	// A refused address asks nothing.
	before := confirmCount(h.prompter)
	if _, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOwn, OwnAddr: "10.0.0.1:9050"}); err == nil {
		t.Fatal("a remote Tor address was saved")
	}
	if got := confirmCount(h.prompter) - before; got != 0 {
		t.Fatalf("a refused address opened %d dialogs", got)
	}

	req := SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOwn, OwnAddr: "127.0.0.1:9150"}
	h.prompter.confirmAllow = false
	before = confirmCount(h.prompter)
	_, err := h.api.SetServiceMode(ctx, req)
	expectCanceled(t, err)
	expectDialog(t, h, before, "Switch to your own Tor?")
	if mode, addr := storedTor(t, h); mode != store.ModeIncluded || addr != "" {
		t.Fatalf("a declined dialog left Tor %q at %q, want included", mode, addr)
	}

	h.prompter.confirmAllow = true
	before = confirmCount(h.prompter)
	if _, err := h.api.SetServiceMode(ctx, req); err != nil {
		t.Fatal(err)
	}
	expectDialog(t, h, before, "Switch to your own Tor?")
	if mode, addr := storedTor(t, h); mode != store.ModeOwn || addr != "127.0.0.1:9150" {
		t.Fatalf("an approved dialog left Tor %q at %q, want own at 127.0.0.1:9150", mode, addr)
	}
}

func TestFallbackOnNeedsApproval(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	req := executionConfigView{ExecutionConfig: executionstore.ExecutionConfig{AllowRPCSimulationFallback: true}}

	h.prompter.confirmAllow = false
	before := confirmCount(h.prompter)
	_, err := h.api.SetExecutionConfig(ctx, req)
	expectCanceled(t, err)
	expectDialog(t, h, before, "Let your network provider check payments?")
	if cfg, err := h.api.executionStore.GetExecutionConfig(ctx); err != nil || cfg.AllowRPCSimulationFallback {
		t.Fatalf("a declined dialog turned the fallback on: %+v %v", cfg, err)
	}

	h.prompter.confirmAllow = true
	before = confirmCount(h.prompter)
	if _, err := h.api.SetExecutionConfig(ctx, req); err != nil {
		t.Fatal(err)
	}
	expectDialog(t, h, before, "Let your network provider check payments?")
	if cfg, err := h.api.executionStore.GetExecutionConfig(ctx); err != nil || !cfg.AllowRPCSimulationFallback {
		t.Fatalf("an approved dialog left the fallback off: %+v %v", cfg, err)
	}
}

func setLocalChats(t *testing.T, h *testHarness, on bool) {
	t.Helper()
	det, err := h.store.GetDetectorConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	det.LocalChats = on
	if err := h.store.SetDetectorConfig(t.Context(), det); err != nil {
		t.Fatal(err)
	}
}

func storedLocalChats(t *testing.T, h *testHarness) bool {
	t.Helper()
	det, err := h.store.GetDetectorConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return det.LocalChats
}

func TestLocalChatsOffNeedsApproval(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	setLocalChats(t, h, true)
	const title = "Stop checking chats with models on this Mac?"

	h.prompter.confirmAllow = false
	before := confirmCount(h.prompter)
	_, err := h.api.SetDetectorLocalChats(ctx, SetDetectorLocalChatsRequest{LocalChats: false})
	expectCanceled(t, err)
	expectDialog(t, h, before, title)
	if !storedLocalChats(t, h) {
		t.Fatal("a declined dialog turned local chats off")
	}

	h.prompter.confirmAllow = true
	before = confirmCount(h.prompter)
	if _, err := h.api.SetDetectorLocalChats(ctx, SetDetectorLocalChatsRequest{LocalChats: false}); err != nil {
		t.Fatal(err)
	}
	expectDialog(t, h, before, title)
	if storedLocalChats(t, h) {
		t.Fatal("an approved dialog left local chats on")
	}
}

func TestUpgradesNeedNoDialog(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	withFakeHelperHost(t, h)
	h.prompter.confirmAllow = false

	setTorMode(t, h, store.ModeOff, "")
	steps := []struct {
		name string
		call func() error
	}{
		{"Tor off to included", func() error {
			_, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeIncluded})
			return err
		}},
		{"Tor included to included", func() error {
			_, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeIncluded})
			return err
		}},
		{"Tor off to own", func() error {
			setTorMode(t, h, store.ModeOff, "")
			_, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeOwn, OwnAddr: "127.0.0.1:9050"})
			return err
		}},
		{"Tor own to included", func() error {
			_, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceTor, Mode: store.ModeIncluded})
			return err
		}},
		{"simulator included", func() error {
			_, err := h.api.SetServiceMode(ctx, SetServiceModeRequest{Service: ServiceSim, Mode: store.ModeIncluded})
			return err
		}},
		{"fallback true to false", func() error {
			cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
			if err != nil {
				return err
			}
			cfg.AllowRPCSimulationFallback = true
			if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
				return err
			}
			_, err = h.api.SetExecutionConfig(ctx, executionConfigView{})
			return err
		}},
		{"fallback stays on with a new search address", func() error {
			cfg, err := h.api.executionStore.GetExecutionConfig(ctx)
			if err != nil {
				return err
			}
			cfg.AllowRPCSimulationFallback = true
			if err := h.api.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
				return err
			}
			_, err = h.api.SetExecutionConfig(ctx, executionConfigView{ExecutionConfig: executionstore.ExecutionConfig{
				AllowRPCSimulationFallback: true, SearchURL: "https://search.example.com",
			}})
			return err
		}},
		{"local chats false to true", func() error {
			setLocalChats(t, h, false)
			_, err := h.api.SetDetectorLocalChats(ctx, SetDetectorLocalChatsRequest{LocalChats: true})
			return err
		}},
	}
	for _, step := range steps {
		before := confirmCount(h.prompter)
		if err := step.call(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := confirmCount(h.prompter) - before; got != 0 {
			t.Fatalf("%s opened %d dialogs (%q)", step.name, got, h.prompter.lastConfirm().Title)
		}
	}
	if mode, _ := storedTor(t, h); mode != store.ModeIncluded {
		t.Fatalf("Tor = %q after the upgrades, want included", mode)
	}
	if !storedLocalChats(t, h) {
		t.Fatal("local chats stayed off")
	}
}
