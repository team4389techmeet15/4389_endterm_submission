//go:build darwin

package main

import (
	"context"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeClock holds restart timers until the test fires them.
type fakeClock struct {
	mu     sync.Mutex
	timers []*fakeTimer
}

type fakeTimer struct {
	d       time.Duration
	f       func()
	stopped bool
}

func (c *fakeClock) afterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ft := &fakeTimer{d: d, f: f}
	c.timers = append(c.timers, ft)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		was := !ft.stopped
		ft.stopped = true
		return was
	}
}

// pending lists the durations of the timers that are neither fired nor stopped.
func (c *fakeClock) pending() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for _, ft := range c.timers {
		if !ft.stopped {
			out = append(out, ft.d)
		}
	}
	return out
}

// fire waits for a pending timer of d and runs it.
func (c *fakeClock) fire(t *testing.T, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		for _, ft := range c.timers {
			if !ft.stopped && ft.d == d {
				ft.stopped = true
				c.mu.Unlock()
				ft.f()
				return
			}
		}
		c.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %v timer was set; pending %v", d, c.pending())
}

// newTestSupervisor runs specs with data under a fresh folder. Every service
// stops when the test ends.
func newTestSupervisor(t *testing.T, specs map[string]serviceSpec) (*supervisor, *fakeClock) {
	t.Helper()
	clk := &fakeClock{}
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newSupervisor(paths{Data: data}, specs, clk)
	s.grace = 2 * time.Second
	s.pollEvery = 20 * time.Millisecond
	t.Cleanup(s.stopAll)
	return s, clk
}

func fixed(path string) func(paths) string { return func(paths) string { return path } }

func argvOf(argv ...string) func(startInput) ([]string, error) {
	return func(startInput) ([]string, error) { return argv, nil }
}

// command is a spec that runs argv directly, with no sandbox.
func command(argv ...string) serviceSpec {
	return serviceSpec{program: fixed(argv[0]), argv: argvOf(argv...)}
}

func statusOf(s *supervisor, name string) (serviceStatus, bool) {
	for _, st := range s.snapshot() {
		if st.Service == name {
			return st, true
		}
	}
	return serviceStatus{}, false
}

// waitStatus waits until the status of name meets cond.
func waitStatus(t *testing.T, s *supervisor, name string, cond func(serviceStatus) bool) serviceStatus {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		st, _ := statusOf(s, name)
		if cond(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("status of %s is %+v", name, st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func inState(state string) func(serviceStatus) bool {
	return func(st serviceStatus) bool { return st.State == state }
}

// pidOf waits for the running process of name and returns its PID.
func pidOf(t *testing.T, s *supervisor, name string) int {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		r := s.services[name].run
		s.mu.Unlock()
		if r != nil {
			return r.pid
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s has no process", name)
	return 0
}

// groupGone waits until no process is left in process group pgid.
func groupGone(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.Now().Add(waitLimit)
	for {
		err := syscall.Kill(-pgid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process group %d is still there (kill: %v)", pgid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitLog waits until the log of name holds want.
func waitLog(t *testing.T, s *supervisor, name, want string) string {
	t.Helper()
	path := filepath.Join(s.paths.Data, "logs", name+".log")
	deadline := time.Now().Add(waitLimit)
	for {
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), want) {
			return string(b)
		}
		if time.Now().After(deadline) {
			t.Fatalf("log of %s is %q, want it to hold %q", name, b, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func applyOn(t *testing.T, s *supervisor, name string, chainID uint64) {
	t.Helper()
	if err := s.apply(applyRequest{Service: name, On: true, ChainID: chainID}); err != nil {
		t.Fatalf("apply %s: %v", name, err)
	}
}

func TestRestartDelays(t *testing.T) {
	for _, tc := range []struct {
		restarts int
		d        time.Duration
		ok       bool
	}{
		{0, time.Second, true},
		{1, 5 * time.Second, true},
		{2, 30 * time.Second, true},
		{3, 0, false},
		{4, 0, false},
	} {
		d, ok := restartDelay(tc.restarts)
		if d != tc.d || ok != tc.ok {
			t.Errorf("restartDelay(%d) = %v, %t; want %v, %t", tc.restarts, d, ok, tc.d, tc.ok)
		}
	}
	if stopGrace != 10*time.Second {
		t.Errorf("stopGrace is %v, want 10s", stopGrace)
	}
	if restartDecay != 10*time.Minute {
		t.Errorf("restartDecay is %v, want 10m", restartDecay)
	}
}

// After a service runs ready for restartDecay, its earlier restarts no longer
// count, so a crash much later starts again from the first delay.
func TestRestartCountDecaysAfterAStableRun(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "crashed-once")
	spec := listenerSpec(t, "", "")
	env := spec.env
	spec.env = func(in startInput) []string { return append(env(in), "AL_HELPER_CRASH_ONCE="+flag) }
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: spec})
	s.guardEvery = 20 * time.Millisecond
	s.restartDecay = 400 * time.Millisecond
	applyOn(t, s, serviceSim, chainLocal)
	waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Reason == reasonExited })
	clk.fire(t, time.Second)
	st := waitStatus(t, s, serviceSim, inState(stateReady))
	if st.Restarts != 1 {
		t.Fatalf("ready after one crash: %+v, want 1 restart", st)
	}
	readyAt := time.Now()
	st = waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Restarts == 0 })
	if held := time.Since(readyAt); held < 300*time.Millisecond || st.State != stateReady {
		t.Fatalf("restarts forgiven after %v in %+v, want ready and at least the decay time", held, st)
	}
	// A crash now waits the first delay again, not the second.
	if err := syscall.Kill(pidOf(t, s, serviceSim), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Reason == reasonExited })
	if p := clk.pending(); !slices.Equal(p, []time.Duration{time.Second}) {
		t.Fatalf("pending restarts %v, want [1s]", p)
	}
}

func TestCrashingServiceStopsAfterThreeRestarts(t *testing.T) {
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: command("/usr/bin/false")})
	applyOn(t, s, serviceSim, chainLocal)
	st := waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Reason == reasonExited })
	if st.State != stateStarting || st.Restarts != 0 {
		t.Fatalf("after the first exit: %+v, want starting with 0 restarts", st)
	}
	clk.fire(t, time.Second)
	clk.fire(t, 5*time.Second)
	clk.fire(t, 30*time.Second)
	st = waitStatus(t, s, serviceSim, inState(stateStopped))
	if st.Reason != reasonRestartLimit || st.Restarts != 3 || st.Addr != "" {
		t.Fatalf("after the fourth exit: %+v, want stopped, restart_limit, 3 restarts", st)
	}
	if p := clk.pending(); len(p) != 0 {
		t.Fatalf("timers still pending after the limit: %v", p)
	}
}

func TestRestartResetsCounter(t *testing.T) {
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: command("/usr/bin/false")})
	exhaust := func() {
		t.Helper()
		clk.fire(t, time.Second)
		clk.fire(t, 5*time.Second)
		clk.fire(t, 30*time.Second)
		waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Reason == reasonRestartLimit })
	}
	applyOn(t, s, serviceSim, chainLocal)
	exhaust()

	// The same apply again changes nothing.
	applyOn(t, s, serviceSim, chainLocal)
	time.Sleep(50 * time.Millisecond)
	if st, _ := statusOf(s, serviceSim); st.State != stateStopped || st.Restarts != 3 {
		t.Fatalf("after the same apply: %+v, want it still stopped", st)
	}

	// restart starts again from the first delay.
	if err := s.restart(serviceSim); err != nil {
		t.Fatal(err)
	}
	clk.fire(t, time.Second)
	waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Restarts == 1 })
	clk.fire(t, 5*time.Second)
	clk.fire(t, 30*time.Second)
	waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Reason == reasonRestartLimit })

	// An apply that differs starts again from the first delay too.
	applyOn(t, s, serviceSim, chainSepolia)
	exhaust()
}

func TestRestartOfServiceThatIsOff(t *testing.T) {
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceSim: command("/bin/sleep", "60")})
	if code := refusalCode(s.restart(serviceSim)); code != codeBadRequest {
		t.Fatalf("restart of an off service: code %q, want bad_request", code)
	}
	if code := refusalCode(s.restart(serviceTor)); code != codeUnknownService {
		t.Fatalf("restart of a service the host does not run: code %q, want unknown_service", code)
	}
}

func TestApplyStartsOnceAndStopsOnOff(t *testing.T) {
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceSim: command("/bin/sleep", "60")})
	applyOn(t, s, serviceSim, chainLocal)
	waitStatus(t, s, serviceSim, inState(stateReady))
	first := pidOf(t, s, serviceSim)

	applyOn(t, s, serviceSim, chainLocal)
	time.Sleep(50 * time.Millisecond)
	if pid := pidOf(t, s, serviceSim); pid != first {
		t.Fatalf("the same apply started a new process: %d, then %d", first, pid)
	}

	applyOn(t, s, serviceSim, chainSepolia)
	groupGone(t, first)
	waitStatus(t, s, serviceSim, inState(stateReady))
	second := pidOf(t, s, serviceSim)
	if second == first {
		t.Fatal("an apply that differs kept the old process")
	}

	if err := s.apply(applyRequest{Service: serviceSim}); err != nil {
		t.Fatal(err)
	}
	groupGone(t, second)
	if st := waitStatus(t, s, serviceSim, inState(stateOff)); st != (serviceStatus{Service: serviceSim, State: stateOff}) {
		t.Fatalf("after off: %+v", st)
	}
}

func TestApplyToServiceTheHostDoesNotRun(t *testing.T) {
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceSim: command("/bin/sleep", "60")})
	if code := refusalCode(s.apply(applyRequest{Service: serviceTor, On: true})); code != codeUnknownService {
		t.Fatalf("on: code %q, want unknown_service", code)
	}
	if err := s.apply(applyRequest{Service: serviceTor}); err != nil {
		t.Fatalf("off: %v, want nil", err)
	}
	if got := s.snapshot(); !slices.Equal(got, []serviceStatus{{Service: serviceSim, State: stateOff}}) {
		t.Fatalf("snapshot %+v, want only sim, off", got)
	}
}

func TestStopSendsTermThenKill(t *testing.T) {
	t.Run("TERM", func(t *testing.T) {
		s, _ := newTestSupervisor(t, map[string]serviceSpec{
			serviceSim: command("/bin/sh", "-c", `trap 'echo got-term; exit 0' TERM; sleep 60 & echo armed; wait`),
		})
		s.grace = 5 * time.Second
		applyOn(t, s, serviceSim, chainLocal)
		pid := pidOf(t, s, serviceSim)
		waitLog(t, s, serviceSim, "armed")
		start := time.Now()
		s.stopAll()
		if took := time.Since(start); took >= s.grace {
			t.Fatalf("stop took %v, so TERM did not stop the service", took)
		}
		waitLog(t, s, serviceSim, "got-term")
		groupGone(t, pid)
	})
	t.Run("KILL after grace", func(t *testing.T) {
		s, _ := newTestSupervisor(t, map[string]serviceSpec{
			serviceSim: command("/bin/sh", "-c", `trap "" TERM; echo armed; sleep 60`),
		})
		s.grace = 200 * time.Millisecond
		applyOn(t, s, serviceSim, chainLocal)
		pid := pidOf(t, s, serviceSim)
		waitLog(t, s, serviceSim, "armed")
		start := time.Now()
		s.stopAll()
		if took := time.Since(start); took < s.grace {
			t.Fatalf("stop took %v, less than the grace", took)
		}
		groupGone(t, pid)
		if st, _ := statusOf(s, serviceSim); st.State != stateOff {
			t.Fatalf("after stopAll: %+v", st)
		}
	})
}

func TestStopAllStopsEveryServiceAndRefusesLaterApplies(t *testing.T) {
	s, _ := newTestSupervisor(t, map[string]serviceSpec{
		serviceTor: command("/bin/sleep", "60"),
		serviceSim: command("/bin/sleep", "60"),
	})
	if err := s.apply(applyRequest{Service: serviceTor, On: true}); err != nil {
		t.Fatal(err)
	}
	applyOn(t, s, serviceSim, chainLocal)
	tor, sim := pidOf(t, s, serviceTor), pidOf(t, s, serviceSim)

	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.stopAll()
			// Every caller returns only after every service has stopped.
			for _, pid := range []int{tor, sim} {
				if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
					t.Errorf("stopAll returned while process group %d remains (kill: %v)", pid, err)
				}
			}
		}()
	}
	wg.Wait()
	groupGone(t, tor)
	groupGone(t, sim)
	want := []serviceStatus{{Service: serviceTor, State: stateOff}, {Service: serviceSim, State: stateOff}}
	if got := s.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("snapshot %+v, want %+v", got, want)
	}
	if code := refusalCode(s.apply(applyRequest{Service: serviceSim, On: true, ChainID: chainLocal})); code != codeBusy {
		t.Fatalf("apply after stopAll: code %q, want busy", code)
	}
	if code := refusalCode(s.restart(serviceSim)); code != codeBusy {
		t.Fatalf("restart after stopAll: code %q, want busy", code)
	}
}

func TestStartEnvIsFixed(t *testing.T) {
	t.Setenv("HOME", "/inherited/home")
	t.Setenv("AL_INHERITED", "1")
	for _, tc := range []struct {
		name string
		env  func(startInput) []string
		want []string
	}{
		{"no variables", nil, []string{"PATH=/usr/bin:/bin"}},
		{"spec variables", func(startInput) []string { return []string{"HOME=/spec/home", "AL_SPEC=2"} },
			[]string{"AL_SPEC=2", "HOME=/spec/home", "PATH=/usr/bin:/bin"}},
		{"spec PATH loses", func(startInput) []string { return []string{"PATH=/opt/homebrew/bin"} },
			[]string{"PATH=/usr/bin:/bin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := command("/usr/bin/env")
			spec.env = tc.env
			s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceSim: spec})
			applyOn(t, s, serviceSim, chainLocal)
			waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Reason == reasonExited })
			b, err := os.ReadFile(filepath.Join(s.paths.Data, "logs", "sim.log"))
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Fields(string(b))
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("environment %q, want %q", got, tc.want)
			}
		})
	}
}

func TestServiceRunsInItsDataFolderWithOwnerOnlyLog(t *testing.T) {
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceSim: command("/bin/pwd")})
	applyOn(t, s, serviceSim, chainLocal)
	dir := filepath.Join(s.paths.Data, serviceSim)
	waitLog(t, s, serviceSim, dir+"\n")
	for _, p := range []string{dir, filepath.Join(s.paths.Data, "logs"), filepath.Join(s.paths.Data, "run")} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Errorf("%s mode %v, want 0700", filepath.Base(p), st.Mode().Perm())
		}
	}
	st, err := os.Stat(filepath.Join(s.paths.Data, "logs", "sim.log"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("log mode %v, want 0600", st.Mode().Perm())
	}
}

func TestReadyReportsProgressThenReady(t *testing.T) {
	var done atomic.Bool
	var pids sync.Map
	spec := command("/bin/sleep", "60")
	spec.ready = func(_ context.Context, _ startInput, pid int) (int, bool, string) {
		pids.Store(pid, true)
		if done.Load() {
			return 100, true, ""
		}
		return 40, false, ""
	}
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceTor: spec})
	if err := s.apply(applyRequest{Service: serviceTor, On: true}); err != nil {
		t.Fatal(err)
	}
	st := waitStatus(t, s, serviceTor, func(st serviceStatus) bool { return st.Progress == 40 })
	if st.State != stateStarting {
		t.Fatalf("while not done: %+v, want starting", st)
	}
	done.Store(true)
	st = waitStatus(t, s, serviceTor, inState(stateReady))
	if st.Progress != 100 || st.Reason != "" {
		t.Fatalf("when done: %+v", st)
	}
	if _, ok := pids.Load(pidOf(t, s, serviceTor)); !ok {
		t.Fatal("ready was not given the service's PID")
	}
}

func TestReadyReasonStopsWithoutRestart(t *testing.T) {
	var checked atomic.Int64
	spec := command("/bin/sleep", "60")
	spec.ready = func(_ context.Context, _ startInput, pid int) (int, bool, string) {
		checked.Store(int64(pid))
		return 0, false, reasonChainMismatch
	}
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: spec})
	applyOn(t, s, serviceSim, chainLocal)
	st := waitStatus(t, s, serviceSim, inState(stateStopped))
	pid := int(checked.Load())
	if st.Reason != reasonChainMismatch || st.Restarts != 0 {
		t.Fatalf("%+v, want stopped with chain_mismatch and no restart", st)
	}
	groupGone(t, pid)
	time.Sleep(50 * time.Millisecond)
	if p := clk.pending(); len(p) != 0 {
		t.Fatalf("a restart was scheduled: %v", p)
	}
	if st, _ := statusOf(s, serviceSim); st.State != stateStopped || st.Reason != reasonChainMismatch {
		t.Fatalf("after the exit: %+v", st)
	}
}

func TestStartFailuresAreReported(t *testing.T) {
	sleep := command("/bin/sleep", "60")
	missing := sleep
	missing.program = fixed("/nonexistent/MacOS/anvil")
	badArgv := sleep
	badArgv.argv = func(startInput) ([]string, error) { return nil, errors.New("no checkpoint") }
	badFiles := sleep
	badFiles.files = func(startInput) error { return errors.New("disk full") }
	relative := command("sleep", "60")
	relative.program = fixed("/bin/sleep")
	for _, tc := range []struct {
		name   string
		spec   serviceSpec
		state  string
		reason string
	}{
		{"program not bundled", missing, stateMissing, reasonNotBundled},
		{"argv refused", badArgv, stateStopped, reasonBadSettings},
		{"files failed", badFiles, stateStopped, reasonStartFailed},
		{"relative argv", relative, stateStopped, reasonStartFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: tc.spec})
			applyOn(t, s, serviceSim, chainLocal)
			st := waitStatus(t, s, serviceSim, inState(tc.state))
			if st.Reason != tc.reason || st.Restarts != 0 {
				t.Fatalf("%+v, want %s with %s", st, tc.state, tc.reason)
			}
			s.mu.Lock()
			r := s.services[serviceSim].run
			s.mu.Unlock()
			if r != nil {
				t.Fatal("a process runs after a failed start")
			}
			if p := clk.pending(); len(p) != 0 {
				t.Fatalf("a restart was scheduled: %v", p)
			}
		})
	}
}

func TestSameApplyComparesTheKeyByValue(t *testing.T) {
	a := applyRequest{Service: serviceDetector, On: true, DetectorKey: keyOf(strings.Repeat("a", 64))}
	b := applyRequest{Service: serviceDetector, On: true, DetectorKey: keyOf(strings.Repeat("a", 64))}
	c := applyRequest{Service: serviceDetector, On: true, DetectorKey: keyOf(strings.Repeat("b", 64))}
	d := applyRequest{Service: serviceDetector, On: true}
	if !sameApply(a, b) {
		t.Error("two copies of one key differ")
	}
	if sameApply(a, c) || sameApply(a, d) || sameApply(d, a) {
		t.Error("different keys compare the same")
	}
	if sameApply(applyRequest{Service: serviceSim, On: true, ChainID: chainLocal}, applyRequest{Service: serviceSim, On: true, ChainID: chainSepolia}) {
		t.Error("different chain IDs compare the same")
	}
}

func TestOffClearsTheSavedRequest(t *testing.T) {
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceDetector: command("/bin/sleep", "60")})
	on := applyRequest{Service: serviceDetector, On: true, DetectorKey: keyOf(strings.Repeat("c", 64))}
	if err := s.apply(on); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, serviceDetector, inState(stateReady))
	if err := s.apply(applyRequest{Service: serviceDetector}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	req := s.services[serviceDetector].req
	s.mu.Unlock()
	if req != (applyRequest{}) {
		t.Fatal("the host keeps the request of a service that is off")
	}
}

// The supervisor never writes the detector key to the host log, on any path
// from start to failure, restart and stop.
func TestDetectorKeyNeverLogged(t *testing.T) {
	var buf safeBuffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	key := syntheticHex(rand.New(rand.NewPCG(20261127, 5)), 64)
	failing := command("/bin/sleep", "60")
	failing.argv = func(startInput) ([]string, error) { return nil, errors.New("refused") }
	s, clk := newTestSupervisor(t, map[string]serviceSpec{
		serviceDetector: command("/usr/bin/false"),
		serviceHelios:   failing,
	})
	on := applyRequest{Service: serviceDetector, On: true, DetectorKey: keyOf(key)}
	if err := s.apply(on); err != nil {
		t.Fatal(err)
	}
	clk.fire(t, time.Second)
	if err := s.restart(serviceDetector); err != nil {
		t.Fatal(err)
	}
	clk.fire(t, time.Second)
	if err := s.apply(applyRequest{Service: serviceHelios, On: true, ExecToken: key[:32], BeaconToken: key[32:]}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, serviceHelios, inState(stateStopped))
	s.stopAll()
	out := buf.String()
	if !strings.Contains(out, "detector: turned on") || !strings.Contains(out, "helios: not started") {
		t.Fatalf("the log capture missed the supervisor lines:\n%s", out)
	}
	for _, part := range []string{key[:16], key[16:32], key[32:48], key[48:]} {
		if strings.Contains(out, part) {
			t.Fatalf("the log holds part of a key or token:\n%s", out)
		}
	}
}

// The snapshot tells the app whether Helios holds a cached checkpoint, also
// while Helios is off, so the app knows whether to fetch and check one.
func TestSnapshotReportsCheckpointCached(t *testing.T) {
	spec := command("/bin/sleep", "60")
	spec.checkpointCached = heliosCheckpointCached
	s, _ := newTestSupervisor(t, map[string]serviceSpec{serviceHelios: spec, serviceSim: command("/bin/sleep", "60")})
	if st, _ := statusOf(s, serviceHelios); st.CheckpointCached || st.State != stateOff {
		t.Fatalf("no cache: %+v", st)
	}
	dir := filepath.Join(s.paths.Data, serviceHelios, "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "checkpoint"), make([]byte, 32), 0o644); err != nil {
		t.Fatal(err)
	}
	if st, _ := statusOf(s, serviceHelios); !st.CheckpointCached || st.State != stateOff {
		t.Fatalf("cache, off: %+v", st)
	}
	if st, _ := statusOf(s, serviceSim); st.CheckpointCached {
		t.Fatalf("sim reports a checkpoint: %+v", st)
	}
}

// in.applied is true only for the first start after an apply that turns a
// service on or changes it, so a spec can act once per apply.
func TestAppliedOnlyOnFirstStartAfterApply(t *testing.T) {
	var mu sync.Mutex
	var seen []bool
	spec := command("/bin/sleep", "60")
	spec.files = func(in startInput) error {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, in.applied)
		return nil
	}
	starts := func() []bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
	s, clk := newTestSupervisor(t, map[string]serviceSpec{serviceSim: spec})
	waitStarts := func(n int) {
		t.Helper()
		waitFor(t, func() bool { return len(starts()) == n })
		waitStatus(t, s, serviceSim, inState(stateReady))
	}

	applyOn(t, s, serviceSim, chainLocal)
	waitStarts(1)
	if err := s.restart(serviceSim); err != nil {
		t.Fatal(err)
	}
	waitStarts(2)
	if err := syscall.Kill(-pidOf(t, s, serviceSim), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, serviceSim, func(st serviceStatus) bool { return st.Reason == reasonExited })
	clk.fire(t, time.Second)
	waitStarts(3)
	applyOn(t, s, serviceSim, chainSepolia)
	waitStarts(4)
	if err := s.apply(applyRequest{Service: serviceSim}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, serviceSim, inState(stateOff))
	applyOn(t, s, serviceSim, chainSepolia)
	waitStarts(5)
	if got, want := starts(), []bool{true, false, false, true, true}; !slices.Equal(got, want) {
		t.Fatalf("applied at each start %v, want %v", got, want)
	}
}

// watchStdout copies every byte to the log and sees the ready line only as
// a whole line, never as part of a longer one.
func TestWatchStdoutSeesOnlyWholeReadyLine(t *testing.T) {
	const line = "accesslayer-detector ready"
	for _, tc := range []struct {
		name string
		in   string
		seen bool
	}{
		{"exact", "loading\n" + line + "\nafter\n", true},
		{"suffix", "x" + line + "\n", false},
		{"prefix", line + "!\n", false},
		{"carriage return", line + "\r\n", false},
		{"no newline at the end", line, false},
		// The reader takes 4096 bytes at a time, so the line's tail comes
		// as a chunk of its own.
		{"tail of a long line", strings.Repeat("y", 8192) + line + "\n", false},
		{"after a long line", strings.Repeat("y", 10000) + "\n" + line + "\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			logPath := filepath.Join(t.TempDir(), "detector.log")
			logFile, err := openAppend(logPath)
			if err != nil {
				t.Fatal(err)
			}
			seen := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				watchStdout(r, logFile, line, seen)
			}()
			if _, err := io.WriteString(w, tc.in); err != nil {
				t.Fatal(err)
			}
			w.Close()
			<-done
			got := false
			select {
			case <-seen:
				got = true
			default:
			}
			if got != tc.seen {
				t.Fatalf("seen %t, want %t", got, tc.seen)
			}
			if b, _ := os.ReadFile(logPath); string(b) != tc.in {
				t.Fatalf("log holds %d bytes, want all %d", len(b), len(tc.in))
			}
		})
	}
}
