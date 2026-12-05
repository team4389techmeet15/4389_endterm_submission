package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"accesslayer/internal/app"
	"accesslayer/internal/store"
)

// fakeTor is a Tor that is ready on port 9150 once started.
type fakeTor struct {
	mu      sync.Mutex
	running bool
	starts  int
	dirs    [2]string
}

func (f *fakeTor) start(state, cache string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running, f.dirs = true, [2]string{state, cache}
	f.starts++
	return nil
}

func (f *fakeTor) status() (serviceState, uint16, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.running {
		return stateOff, 0, 0
	}
	return stateReady, 9150, 100
}

func (f *fakeTor) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = false
}

func (f *fakeTor) isRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

// The app's own helper host client starts the included Tor through the in-process host, and
// the Status section shows it ready; ending the lease stops it, as on desktop.
func TestMobileHostRunsTheIncludedTor(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetTorMode(ctx, store.ModeIncluded, "", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	tor := &fakeTor{}
	host := newMobileHost(tor, newHeliosEngine(), newDetectorEngine(), dir, "")
	api := app.New(app.Dependencies{Store: st, HelperHost: host, Lifetime: ctx})
	app.SyncStartupServices(ctx, api)

	deadline := time.Now().Add(10 * time.Second)
	var view app.ServiceView
	for time.Now().Before(deadline) {
		res, err := api.GetStatus(ctx, app.GetStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range res.Services {
			if s.Service == app.ServiceTor {
				view = s
			}
		}
		if view.State == app.RowReady {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if view.State != app.RowReady {
		t.Fatalf("tor row %+v, want ready", view)
	}
	if tor.starts != 1 || tor.dirs[0] != filepath.Join(dir, "tor", "state") {
		t.Fatalf("starts %d, folders %v", tor.starts, tor.dirs)
	}
	if fi, err := os.Stat(filepath.Join(dir, "tor")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("tor folder: %v %v", fi, err)
	}

	app.ShutdownAPI(api)
	deadline = time.Now().Add(5 * time.Second)
	for tor.isRunning() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if tor.isRunning() {
		t.Fatal("tor still runs after the lease ended")
	}
}

// Only one lease at a time, and a request without the lease's nonce is refused.
func TestMobileHostGuardsTheLease(t *testing.T) {
	host := newMobileHost(&fakeTor{}, newHeliosEngine(), newDetectorEngine(), t.TempDir(), "")
	conn, err := host.ConnectHelperHost()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.ConnectHelperHost(); err != app.ErrHelperHostBusy {
		t.Fatalf("second lease: %v", err)
	}
	buf := make([]byte, 256)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:9]) != `{"id":0,"` {
		t.Fatalf("hello %q", buf[:n])
	}
	if _, err := conn.Write([]byte(`{"id":1,"nonce":"00","op":"lease"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	n, err = conn.Read(buf)
	if err != nil || string(buf[:n]) != `{"id":1,"ok":false,"code":"forbidden"}`+"\n" {
		t.Fatalf("wrong nonce: %q %v", buf[:n], err)
	}
	_ = conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := host.ConnectHelperHost(); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the host never freed the lease")
}

// fakeHelios records its starts and is ready on port 8545.
type fakeHelios struct {
	mu      sync.Mutex
	running bool
	starts  [][4]string
}

func (f *fakeHelios) start(data, exec, cons, cp string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = true
	f.starts = append(f.starts, [4]string{data, exec, cons, cp})
	return nil
}

func (f *fakeHelios) status() (serviceState, uint16) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.running {
		return stateOff, 0
	}
	return stateReady, 8545
}

func (f *fakeHelios) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = false
}

// Helios starts with the app's two relay sessions and the checked checkpoint, starts again
// only when the plan changes, and starts from its cache once it has one.
func TestMobileHostRunsHelios(t *testing.T) {
	dir := t.TempDir()
	hel := &fakeHelios{}
	h := newMobileHost(&fakeTor{}, hel, newDetectorEngine(), dir, "")
	exec, beacon := strings.Repeat("a", 32), strings.Repeat("b", 32)
	cp := "0x" + strings.Repeat("cd", 32)
	plan := applyReq{Service: app.ServiceHelios, On: true, ExecToken: exec, BeaconToken: beacon, Checkpoint: cp}

	if code := h.apply(applyReq{Service: app.ServiceHelios, On: true, ExecToken: "x", BeaconToken: beacon, Checkpoint: cp}); code != "bad_settings" {
		t.Fatalf("bad token: %q", code)
	}
	if code := h.apply(applyReq{Service: app.ServiceHelios, On: true, ExecToken: exec, BeaconToken: beacon}); code != "bad_settings" {
		t.Fatalf("no checkpoint and no cache: %q", code)
	}
	if code := h.apply(plan); code != "" {
		t.Fatal(code)
	}
	want := [4]string{filepath.Join(dir, "helios", "data"), "http://127.0.0.1:42872/h/" + exec, "http://127.0.0.1:42872/b/" + beacon, cp}
	if len(hel.starts) != 1 || hel.starts[0] != want {
		t.Fatalf("starts %v", hel.starts)
	}
	if code := h.apply(plan); code != "" || len(hel.starts) != 1 {
		t.Fatalf("the same plan started Helios again: %v", hel.starts)
	}
	var row app.HostServiceStatus
	for _, s := range h.services() {
		if s.Service == app.ServiceHelios {
			row = s
		}
	}
	if row.State != "ready" || row.Addr != "127.0.0.1:8545" || row.CheckpointCached || row.Generation != 1 {
		t.Fatalf("status %+v", row)
	}

	// Helios cached a checkpoint: a new plan starts it from the cache.
	if err := os.WriteFile(filepath.Join(dir, "helios", "data", "checkpoint"), make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	plan.ExecToken = strings.Repeat("c", 32)
	if code := h.apply(plan); code != "" || len(hel.starts) != 2 || hel.starts[1][3] != "" {
		t.Fatalf("restart from cache: %q %v", code, hel.starts)
	}
	if code := h.apply(applyReq{Service: app.ServiceHelios}); code != "" || hel.running {
		t.Fatal("off did not stop Helios")
	}
}
