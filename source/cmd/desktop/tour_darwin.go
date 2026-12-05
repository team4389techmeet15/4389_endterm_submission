//go:build darwin && gate

package main

/*
#include "shell_darwin.h"
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"accesslayer/internal/app"
)

// tourShell runs the real services against a fresh data folder inside the container and
// approves native confirmations automatically. Dialog approval is the only simulated part;
// the WebView, IPC, Go core, SQLite and the model server are real.
type tourShell struct {
	*darwinShell
	dataDir string
}

func (t *tourShell) DataDir() (string, error) { return t.dataDir, nil }
func (t *tourShell) Confirm(_ context.Context, req app.ConfirmRequest) (bool, error) {
	if req.Sensitive {
		return false, nil // the tour never shows a secret, so it never confirms one
	}
	return true, nil
}
func (t *tourShell) ReadSecret(context.Context, app.SecretPromptRequest) ([]byte, bool, error) {
	return nil, false, nil
}

// runTour drives the real UI through first run, local chat, Stop, Settings and Wallet,
// snapshotting the WebView in light and dark appearance. It needs a running llama-server
// at the llama-server preset's default URL.
func runTour(shell *darwinShell, outDir string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	fail := func(step string, err error) int {
		fmt.Fprintf(os.Stderr, "tour: %s: %v\n", step, err)
		return 1
	}
	select {
	case <-shell.pageLoadedCh:
	case <-ctx.Done():
		return fail("page load", ctx.Err())
	}

	snap := func(name string) error {
		for _, mode := range []struct {
			appearance C.int
			suffix     string
		}{{1, "light"}, {2, "dark"}} {
			C.al_probe_set_appearance(mode.appearance)
			time.Sleep(400 * time.Millisecond)
			path := filepath.Join(outDir, name+"-"+mode.suffix+".png")
			cPath := C.CString(path)
			ok := C.al_probe_snapshot(cPath)
			C.free(unsafe.Pointer(cPath))
			if ok != 1 {
				return fmt.Errorf("snapshot %s failed", path)
			}
		}
		C.al_probe_set_appearance(1)
		return nil
	}
	// run evaluates a step in the app world; helpers find controls by their visible text.
	run := func(step, body string) error {
		res, err := shell.evalAppJS(ctx, tourHelpers+body)
		if err != nil {
			return fmt.Errorf("%s: %w", step, err)
		}
		if res != "ok" {
			return fmt.Errorf("%s: %s", step, res)
		}
		return nil
	}

	steps := []struct {
		name, js, shot string
	}{
		{"first run", `await waitText("Set up Access Layer"); return "ok";`, "setup-firstrun"},
		{"check connection", `await click("Check connection"); await waitText("Server reachable"); return "ok";`, ""},
		{"test prompt", `await click("Send test prompt"); await waitText("Activate within", 60000); return "ok";`, "setup-model-verified"},
		{"activate", `await click("Activate and continue"); await waitText("Skip for now"); return "ok";`, "setup-rpc"},
		{"skip rpc", `await click("Skip for now"); await waitText("Skip and start chatting"); return "ok";`, "setup-wallet"},
		{"start chatting", `await click("Skip and start chatting"); await waitSel("#composer-input"); return "ok";`, "chat-empty"},
		{"send", `await type("#composer-input", "Count from 1 to 5, separated by commas."); await clickSel('[aria-label="Send message"]'); await waitText("1, 2, 3", 60000); await waitGone('[aria-label="Stop generating"], .composer-stop', 60000); return "ok";`, "chat-complete"},
		{"stream", `await type("#composer-input", "Write a detailed 500 word explanation of how Ethereum blocks, gas limits, base fees, priority fees, and EIP-1559 work."); await clickSel('[aria-label="Send message"]'); await waitSel(".composer-stop", 30000); await sleep(350); return "ok";`, "chat-streaming"},
		{"stop", `window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true })); await waitGone(".composer-stop", 30000); await waitText("Stopped", 10000); return "ok";`, "chat-stopped"},
		{"settings", `window.dispatchEvent(new KeyboardEvent("keydown", { key: ",", metaKey: true, bubbles: true })); await waitText("Keychain", 10000); return "ok";`, "settings"},
		{"wallet", `await clickSel('nav [aria-label="Wallet"], .sidebar-nav button, a'); return "ok";`, ""},
	}
	for _, st := range steps {
		if err := run(st.name, st.js); err != nil {
			if st.name == "wallet" {
				break
			}
			_ = snap("failed-" + strings.ReplaceAll(st.name, " ", "-"))
			return fail(st.name, err)
		}
		if st.shot != "" {
			if err := snap(st.shot); err != nil {
				return fail(st.name, err)
			}
		}
	}
	walletSteps := []struct{ name, js, shot string }{
		{"open wallet", `await clickText("Wallet"); await waitText("Watch an address", 10000); return "ok";`, "wallet-empty"},
		{"watch address", `await type('input[placeholder="0x…"]', "0x52908400098527886e0f7030069857d2e4169ee7"); document.querySelector('input[placeholder="0x…"]').dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true })); await waitText("0x52908400098527886E0F7030069857D2E4169EE7", 10000); return "ok";`, "wallet-watch-only"},
	}
	for _, st := range walletSteps {
		if err := run(st.name, st.js); err != nil {
			_ = snap("failed-" + strings.ReplaceAll(st.name, " ", "-"))
			return fail(st.name, err)
		}
		if err := snap(st.shot); err != nil {
			return fail(st.name, err)
		}
	}
	fmt.Fprintf(os.Stderr, "tour: complete\n")
	return 0
}

const tourHelpers = `
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const until = async (fn, ms = 15000, what = "condition") => {
	const end = Date.now() + ms;
	while (Date.now() < end) { const v = fn(); if (v) return v; await sleep(50); }
	throw new Error("timed out waiting for " + what);
};
const waitText = (t, ms) => until(() => (document.body.textContent || "").includes(t), ms, JSON.stringify(t));
const waitSel = (s, ms) => until(() => document.querySelector(s), ms, s);
const waitGone = (s, ms) => until(() => !document.querySelector(s), ms, "no " + s);
const findButton = (t) => [...document.querySelectorAll("button")].find((b) => !b.disabled && (b.textContent || "").trim().startsWith(t));
const click = async (t, ms) => (await until(() => findButton(t), ms, "button " + JSON.stringify(t))).click();
const clickText = async (t, ms) => (await until(() => [...document.querySelectorAll("button, a, [role=button]")].find((b) => (b.textContent || "").trim().startsWith(t)), ms, JSON.stringify(t))).click();
const clickSel = async (s, ms) => (await until(() => { const e = document.querySelector(s); return e && !e.disabled ? e : null; }, ms, s)).click();
const type = async (s, text) => {
	const el = await waitSel(s);
	el.focus();
	el.value = text;
	el.dispatchEvent(new Event("input", { bubbles: true }));
	await sleep(50);
};
`

// HelperHost returns nil: a tour must not open the real app's helper host or
// stop its services.
func (t *tourShell) HelperHost() app.HelperHostPort { return nil }
