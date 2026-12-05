//go:build darwin

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestPruneKeepsLocalnetAndDetector(t *testing.T) {
	data := t.TempDir()
	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour)
	touch := func(path string, when time.Time) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for p := path; p != data; p = filepath.Dir(p) {
			if err := os.Chtimes(p, when, when); err != nil {
				t.Fatal(err)
			}
		}
	}
	all := []string{serviceTor, serviceSim, serviceLocalnet, serviceHelios, serviceDetector}
	for _, name := range all {
		touch(filepath.Join(data, name, "deep", "file"), old)
		touch(filepath.Join(data, "logs", name+".log"), old)
	}
	touch(filepath.Join(data, "logs", "helperhost.log"), old)
	touch(filepath.Join(data, "run", "sim.pid"), old)

	pruneStopped(data, func(string) bool { return false }, now, stoppedMaxAge)

	exists := func(p string) bool {
		_, err := os.Lstat(filepath.Join(data, p))
		return err == nil
	}
	for _, name := range []string{serviceTor, serviceSim, serviceHelios} {
		if exists(name) || exists(filepath.Join("logs", name+".log")) {
			t.Errorf("%s: data or log kept after 8 days stopped", name)
		}
	}
	for _, name := range []string{serviceLocalnet, serviceDetector} {
		if !exists(filepath.Join(name, "deep", "file")) || !exists(filepath.Join("logs", name+".log")) {
			t.Errorf("%s: data or log deleted", name)
		}
	}
	if !exists(filepath.Join("logs", "helperhost.log")) || !exists(filepath.Join("run", "sim.pid")) {
		t.Error("the host log or the run folder was deleted")
	}
}

func TestPruneKeepsRunningAndRecentServices(t *testing.T) {
	data := t.TempDir()
	now := time.Now()
	write := func(name string, when time.Time) {
		t.Helper()
		dir := filepath.Join(data, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(dir, "f")
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{f, dir} {
			if err := os.Chtimes(p, when, when); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(serviceTor, now.Add(-30*24*time.Hour))
	write(serviceSim, now.Add(-6*24*time.Hour))
	write(serviceHelios, now.Add(-30*24*time.Hour))
	// One file changed recently keeps the whole folder.
	recent := filepath.Join(data, serviceHelios, "f")
	if err := os.Chtimes(recent, now, now); err != nil {
		t.Fatal(err)
	}

	pruneStopped(data, func(name string) bool { return name == serviceTor }, now, stoppedMaxAge)

	for _, name := range []string{serviceTor, serviceSim, serviceHelios} {
		if _, err := os.Stat(filepath.Join(data, name)); err != nil {
			t.Errorf("%s deleted: %v", name, err)
		}
	}
}

func TestRotateLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tor.log")
	body := bytes.Repeat([]byte("x"), 11_000_000-3)
	body = append(body, "END"...)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	rotateLog(path)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1048576 || !bytes.HasSuffix(got, []byte("END")) {
		t.Fatalf("log is %d bytes ending %q, want 1048576 ending END", len(got), got[max(0, len(got)-3):])
	}

	exact := bytes.Repeat([]byte("y"), logMaxBytes)
	if err := os.WriteFile(path, exact, 0o600); err != nil {
		t.Fatal(err)
	}
	rotateLog(path)
	if st, _ := os.Stat(path); st.Size() != logMaxBytes {
		t.Fatalf("a log of exactly 10 MiB became %d bytes", st.Size())
	}

	rotateLog(filepath.Join(dir, "missing.log"))
	if _, err := os.Stat(filepath.Join(dir, "missing.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rotateLog created a missing log: %v", err)
	}
}

// TestNewHostStopsOrphansOfCrashedHost starts a service the way the host does,
// through sandbox-exec from a symlinked program, and drops the supervisor
// without stopping it, as a crashed host would.
func TestNewHostStopsOrphansOfCrashedHost(t *testing.T) {
	bin := t.TempDir()
	link := filepath.Join(bin, "anvil")
	if err := os.Symlink("/bin/sleep", link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(link)
	if err != nil {
		t.Fatal(err)
	}
	crashed, _ := newTestSupervisor(t, map[string]serviceSpec{serviceSim: {
		program: fixed(link),
		argv:    argvOf("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", link, "60"),
	}})
	applyOn(t, crashed, serviceSim, chainLocal)
	pid := pidOf(t, crashed, serviceSim)
	runDir := filepath.Join(crashed.paths.Data, "run")
	record := filepath.Join(runDir, "sim.pid")
	waitFor(t, func() bool {
		path, err := pidPath(pid)
		return err == nil && path == real
	})
	if b, err := os.ReadFile(record); err != nil || string(b) != strconv.Itoa(pid)+"\n"+real+"\n" {
		t.Fatalf("pid record %q (%v), want the PID and %s", b, err, real)
	}

	// Another process now runs under a recorded PID: one whose program
	// differs, and one whose program matches but that leads no process group.
	other := startSleep(t, true)
	writeRecord(t, filepath.Join(runDir, "tor.pid"), other.cmd.Process.Pid, "/Applications/Other.app/Contents/MacOS/tor")
	member := startSleep(t, false)
	writeRecord(t, filepath.Join(runDir, "helios.pid"), member.cmd.Process.Pid, real)
	writeRecord(t, filepath.Join(runDir, "localnet.pid"), 0, real)

	stopOrphans(runDir)

	groupGone(t, pid)
	time.Sleep(100 * time.Millisecond)
	for _, p := range []*sleeper{other, member} {
		select {
		case <-p.exited:
			t.Fatalf("stopOrphans stopped process %d, which is not an orphan", p.cmd.Process.Pid)
		default:
		}
	}
	if entries, err := os.ReadDir(runDir); err != nil || len(entries) != 0 {
		t.Fatalf("run folder holds %d entries (%v), want none", len(entries), err)
	}
}

// sleeper is a sleep process that the test reaps, so exited closes when it
// exits. A zombie would still answer a signal 0.
type sleeper struct {
	cmd    *exec.Cmd
	exited chan struct{}
}

// startSleep starts /bin/sleep in its own process group, or in the test's
// group, where it leads no group.
func startSleep(t *testing.T, ownGroup bool) *sleeper {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: ownGroup}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &sleeper{cmd: cmd, exited: make(chan struct{})}
	go func() {
		cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-p.exited
	})
	return p
}

func writeRecord(t *testing.T, path string, pid int, exe string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strconv.Itoa(pid)+"\n"+exe+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
