package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// forkTemp points TMPDIR at a new directory, where a fork makes its temporary scratch
// directory, and returns that directory's fork entries.
func forkTemp(t *testing.T) func() []string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return func() []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Errorf("read TMPDIR: %v", err)
		}
		var out []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "inspect-fork-") {
				out = append(out, e.Name())
			}
		}
		return out
	}
}

// A fork without --scratch removes its scratch directory however it ends: finished, at a
// stub miss, at a prefix divergence, at a refusal, or with a model error.
func TestForkRemovesItsScratchDirectory(t *testing.T) {
	left := forkTemp(t)
	clean := id("turn_", "clean")
	usdc := writeFile(t, "tools.json", `{"get_balance":{"description":"Reads a balance in USDC."}}`)
	m := newModelServer(t, func(r chatRequest) chatReply {
		if strings.Contains(r.description("get_balance"), "USDC") && len(r.Messages) <= 2 {
			return chatReply{calls: [][2]string{{"get_balance", `{"account":"[MY_WALLET]","asset":"USDC"}`}}}
		}
		return balanceModel(r)
	})
	failing := newModelServer(t, func(chatRequest) chatReply { return chatReply{status: 401} })
	diverged := copyDB(t, fixtures.main)
	rewrite(t, diverged, `UPDATE turn_steps SET call_id = 'call_9' WHERE turn_id = '`+clean+`' AND n = 2`)
	byName := "https://localhost:" + m.srv.URL[strings.LastIndex(m.srv.URL, ":")+1:] + "/v1"
	cases := []struct {
		name string
		args []string
		exit int
		want string // a string the output holds
	}{
		{"finished", []string{clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint()}, exitOK, `"outcome":"finished"`},
		{"stub miss", []string{clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint(), "--tool-desc", usdc}, exitOK, `"outcome":"stub_miss"`},
		{"prefix divergence", []string{clean, "--db", diverged, "--from-step", "3", "--endpoint", m.endpoint()}, exitError, `"code":"fork_prefix_diverged"`},
		{"refusal", []string{id("turn_", "local"), "--db", fixtures.main, "--from-step", "1", "--endpoint", byName}, exitError, `"code":"endpoint_refused"`},
		{"model error", []string{clean, "--db", fixtures.main, "--from-step", "1", "--endpoint", failing.endpoint()}, exitOK, `"state":"failed"`},
	}
	for _, c := range cases {
		stdout, stderr, code := runCLI(t, nil, append(append([]string{"fork"}, c.args...), "--json")...)
		if code != c.exit || !strings.Contains(string(stdout), c.want) {
			t.Fatalf("%s: exit %d\n%s%s", c.name, code, stdout, stderr)
		}
		if l := left(); len(l) != 0 {
			t.Fatalf("%s left %v", c.name, l)
		}
	}
}

// An interrupt while the model has not answered ends the fork: the command returns with
// exit 1, and the scratch directory it made is gone.
func TestForkInterruptRemovesItsScratchDirectory(t *testing.T) {
	left := forkTemp(t)
	asked := make(chan []string, 1)
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	m := newModelServer(t, func(chatRequest) chatReply {
		asked <- left()
		return chatReply{hold: never}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		stdout []byte
		code   int
	}
	done := make(chan result, 1)
	go func() {
		stdout, _, code := runCLIContext(ctx, nil, "fork", id("turn_", "clean"), "--db", fixtures.main, "--from-step", "3", "--endpoint", m.endpoint(), "--json")
		done <- result{stdout, code}
	}()
	select {
	case during := <-asked:
		if len(during) != 1 {
			t.Fatalf("while the model was asked, TMPDIR held %v", during)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the model was never asked")
	}
	cancel()
	select {
	case r := <-done:
		var e errorObject
		if r.code != exitError || json.Unmarshal(r.stdout, &e) != nil || e.Code != "interrupted" {
			t.Fatalf("exit %d %s", r.code, r.stdout)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the interrupted fork did not return")
	}
	if l := left(); len(l) != 0 {
		t.Fatalf("the interrupted fork left %v", l)
	}
}

// A fork with --scratch keeps its database there and makes no temporary directory.
func TestForkKeepsTheScratchDirectory(t *testing.T) {
	left := forkTemp(t)
	m := newModelServer(t, balanceModel)
	scratch := filepath.Join(t.TempDir(), "kept")
	if _, code := forkJSON(t, nil, id("turn_", "clean"), "--db", fixtures.main, "--from-step", "1", "--endpoint", m.endpoint(), "--scratch", scratch); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if fi, err := os.Stat(filepath.Join(scratch, "state.db")); err != nil || fi.Size() == 0 {
		t.Fatalf("the kept scratch database: %v", err)
	}
	if l := left(); len(l) != 0 {
		t.Fatalf("a fork with --scratch made %v", l)
	}
}
