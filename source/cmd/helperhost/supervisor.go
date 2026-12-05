//go:build darwin

package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	// stopGrace is how long a service gets to stop after TERM before KILL.
	stopGrace = 10 * time.Second
	// pollEvery is how often the host checks a starting service.
	pollEvery = 250 * time.Millisecond
	// readyDeadline is how long a started service has to listen on each of
	// its ports, unless its spec sets its own.
	readyDeadline = 60 * time.Second
	// guardEvery is how often the host checks where a ready service listens
	// and whether it still serves (refs/pr/10:cmd/desktop/helpers/common.sh:165).
	guardEvery = 30 * time.Second
	// servicePath is the whole PATH of every service.
	servicePath = "PATH=/usr/bin:/bin"
	// portCheckTimeout bounds the check of a saved port.
	portCheckTimeout = time.Second
	// pipeBuf is how many bytes one pipe write takes at once (PIPE_BUF).
	pipeBuf = 512
	// restartDecay is how long a service must run ready before its earlier
	// automatic restarts no longer count.
	restartDecay = 10 * time.Minute
)

// serviceOrder is the order of services in a status snapshot.
var serviceOrder = []string{serviceTor, serviceSim, serviceLocalnet, serviceHelios, serviceDetector, serviceDocreader}

// restartDelay is how long the host waits before it starts a crashed service
// again, after restarts earlier automatic restarts. After three it gives up.
func restartDelay(restarts int) (time.Duration, bool) {
	switch restarts {
	case 0:
		return time.Second, true
	case 1:
		return 5 * time.Second, true
	case 2:
		return 30 * time.Second, true
	}
	return 0, false
}

// serviceSpec is how the host runs one service.
type serviceSpec struct {
	// ports is how many loopback ports the host picks for each start. The
	// first is the service's address.
	ports int
	// savedPort returns the port the app saved for the service's address, or
	// 0 for none. The host never moves a saved port: when another process
	// holds it, the service stops with port_taken and no restart. Nil means
	// none.
	savedPort func(req applyRequest) int
	// program is the absolute path of the service's own executable, which
	// argv starts through sandbox-exec in the same process.
	program func(p paths) string
	// argv is the whole command line. argv[0] is absolute, and no shell runs.
	argv func(in startInput) ([]string, error)
	// env is the environment besides PATH. Nil means none.
	env func(in startInput) []string
	// files writes what the service reads at start. Nil means nothing.
	files func(in startInput) error
	// ready reports whether the running service with process pid is ready.
	// The host calls it only after the process owns every picked port. A
	// reason stops the service with that reason and no restart. Nil means
	// ready once the process owns its ports.
	ready func(ctx context.Context, in startInput, pid int) (progress int, done bool, reason string)
	// healthy reports whether a ready service still serves. The host asks at
	// every guard check. A failed check shows the service as starting with
	// reason behind and no address, and a passing check makes it ready again.
	// The host never stops a service for failed checks, because a restart
	// starts the sync again: only a crash starts the restart policy. Nil
	// means healthy.
	healthy func(ctx context.Context, in startInput) bool
	// checkpointCached reports, for the snapshot, whether the service holds
	// a checkpoint it checked in an earlier run. Nil means it does not.
	checkpointCached func(p paths) bool
	// readyDeadline is how long a started process has to own its ports and
	// print its ready line. Zero means the host's default.
	readyDeadline time.Duration
	// fd3 returns the bytes the service reads from file descriptor 3: an
	// inherited pipe whose write end the host closes before the start, so
	// they never reach argv, the environment or a file. Nil means no file
	// descriptor 3.
	fd3 func(in startInput) ([]byte, error)
	// readyLine is a line the service prints on stdout once it is ready.
	// The host copies stdout to the log and asks ready only after this whole
	// line. Empty means none.
	readyLine string
	// exitReason maps the exit status of a process that exited on its own
	// to a reason that stops the service with no restart. "" leaves it to
	// the restart policy, as does a nil exitReason.
	exitReason func(code int) string
}

// startInput is what a spec builds one start from.
type startInput struct {
	paths paths
	req   applyRequest
	ports []int
	// hostPID is the host's PID, for a service that exits when the host does.
	hostPID int
	// applied is true for the first start after an apply that turned the
	// service on or changed it, and false for a restart, whether the app
	// asked for it or the restart policy ran it.
	applied bool
}

// clock schedules the restart of a crashed service. Tests replace it.
type clock interface {
	afterFunc(d time.Duration, f func()) (stop func() bool)
}

type realClock struct{}

func (realClock) afterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}

// supervisor runs the services the app turns on, restarts a crashed one after
// 1, 5 and 30 seconds, and stops each one with TERM to its process group and,
// after stopGrace, KILL.
type supervisor struct {
	paths paths
	clock clock
	// These are stopGrace, pollEvery, readyDeadline, guardEvery and
	// restartDecay. Tests shorten them.
	grace         time.Duration
	pollEvery     time.Duration
	readyDeadline time.Duration
	guardEvery    time.Duration
	restartDecay  time.Duration

	mu       sync.Mutex
	services map[string]*service
	stopping bool
	stopOnce sync.Once
}

// service is the state of one service. The supervisor's mu guards every
// field except ops.
type service struct {
	name string
	spec serviceSpec
	// ops serializes stopping an old process and starting a new one.
	ops sync.Mutex

	on bool
	// req is the apply that turned the service on. It can hold the detector
	// key, so it is cleared when the service turns off.
	req applyRequest
	// applied is set by an apply and cleared by the next start.
	applied bool
	// gen changes at every apply, restart and stopAll. A process, a pending
	// restart or a transition from an older gen no longer acts.
	gen uint64
	// launches identifies each localnet process, including automatic restarts.
	launches uint64
	restarts int
	run      *process
	// cancelRestart stops the pending automatic restart, if any.
	cancelRestart func() bool
	st            serviceStatus
}

// process is one process of a service.
type process struct {
	cmd   *exec.Cmd
	pid   int
	gen   uint64
	ports []int
	done  chan struct{}
	// lineSeen closes when the process prints its spec's ready line. It is
	// nil when the spec has none.
	lineSeen chan struct{}
	// reason is set when the host stops the process for a reason that a
	// restart does not fix.
	reason string
}

func newSupervisor(p paths, specs map[string]serviceSpec, clk clock) *supervisor {
	s := &supervisor{
		paths:         p,
		clock:         clk,
		grace:         stopGrace,
		pollEvery:     pollEvery,
		readyDeadline: readyDeadline,
		guardEvery:    guardEvery,
		restartDecay:  restartDecay,
		services:      make(map[string]*service, len(specs)),
	}
	for name, spec := range specs {
		s.services[name] = &service{name: name, spec: spec, st: serviceStatus{Service: name, State: stateOff}}
	}
	return s
}

// apply turns a service on with a's settings, or off. An apply equal to the
// current one does nothing, so a service the host gave up on stays stopped.
// The stop of the old process and the start of the new one run in the
// background, and the status shows their progress.
func (s *supervisor) apply(a applyRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, ok := s.services[a.Service]
	switch {
	case !ok && a.On:
		return refuse(codeUnknownService, "this host does not run %s", a.Service)
	case !ok:
		return nil
	case s.stopping:
		return refuse(codeBusy, "the host is stopping")
	case a.On == svc.on && (!a.On || sameApply(a, svc.req)):
		return nil
	}
	svc.on = a.On
	svc.applied = a.On
	svc.req = applyRequest{}
	if a.On {
		svc.req = a
	}
	log.Printf("%s: turned %s", svc.name, onOff(a.On))
	s.restartFresh(svc)
	return nil
}

// restart stops a service that is on and starts it again, with a fresh
// restart count.
func (s *supervisor) restart(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc, ok := s.services[name]
	switch {
	case !ok:
		return refuse(codeUnknownService, "this host does not run %s", name)
	case s.stopping:
		return refuse(codeBusy, "the host is stopping")
	case !svc.on:
		return refuse(codeBadRequest, "%s is off", name)
	}
	log.Printf("%s: restart requested", name)
	s.restartFresh(svc)
	return nil
}

// restartFresh starts a new gen of svc with no restarts counted, and hands
// the stop and start to a transition. The caller holds mu.
func (s *supervisor) restartFresh(svc *service) {
	svc.gen++
	svc.restarts = 0
	if svc.cancelRestart != nil {
		svc.cancelRestart()
		svc.cancelRestart = nil
	}
	svc.st = serviceStatus{Service: svc.name, State: stateOff}
	if svc.on {
		svc.st.State = stateStarting
	}
	go s.transition(svc, svc.gen)
}

// transition stops the process of svc, if any, and starts a new one while svc
// is still on at gen.
func (s *supervisor) transition(svc *service, gen uint64) {
	svc.ops.Lock()
	defer svc.ops.Unlock()
	s.mu.Lock()
	if svc.gen != gen {
		s.mu.Unlock()
		return
	}
	old := svc.run
	svc.run = nil
	s.mu.Unlock()

	s.stopRun(old)

	s.mu.Lock()
	defer s.mu.Unlock()
	if svc.gen == gen && svc.on && !s.stopping {
		s.start(svc)
	}
}

// start runs one process of svc. The caller holds mu. A start that fails is
// reported and not retried.
func (s *supervisor) start(svc *service) {
	in := startInput{paths: s.paths, req: svc.req, hostPID: os.Getpid(), applied: svc.applied}
	svc.applied = false
	fail := func(state, reason string, err error) {
		log.Printf("%s: not started (%s): %v", svc.name, reason, err)
		svc.st = serviceStatus{Service: svc.name, State: state, Reason: reason, Restarts: svc.restarts}
	}
	exe, err := bundledProgram(svc.spec.program(s.paths))
	if err != nil {
		fail(stateMissing, reasonNotBundled, err)
		return
	}
	if svc.spec.savedPort != nil {
		if port := svc.spec.savedPort(in.req); port != 0 {
			if portHeld(port) {
				fail(stateStopped, reasonPortTaken, fmt.Errorf("another process holds port %d", port))
				return
			}
			in.ports = append(in.ports, port)
		}
	}
	for len(in.ports) < svc.spec.ports {
		port, err := pickPort()
		if err != nil {
			fail(stateStopped, reasonStartFailed, err)
			return
		}
		if !slices.Contains(in.ports, port) {
			in.ports = append(in.ports, port)
		}
	}
	argv, err := svc.spec.argv(in)
	if err != nil {
		fail(stateStopped, reasonBadSettings, err)
		return
	}
	if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
		fail(stateStopped, reasonStartFailed, errors.New("argv[0] is not an absolute path"))
		return
	}
	dir := filepath.Join(s.paths.Data, svc.name)
	logs := filepath.Join(s.paths.Data, "logs")
	runDir := filepath.Join(s.paths.Data, "run")
	for _, d := range []string{dir, logs, runDir} {
		if err := ownerOnlyDir(d); err != nil {
			fail(stateStopped, reasonStartFailed, err)
			return
		}
	}
	if svc.spec.files != nil {
		if err := svc.spec.files(in); err != nil {
			fail(stateStopped, reasonStartFailed, err)
			return
		}
	}
	logPath := filepath.Join(logs, svc.name+".log")
	rotateLog(logPath)
	out, err := openAppend(logPath)
	if err != nil {
		fail(stateStopped, reasonStartFailed, err)
		return
	}
	var env []string
	if svc.spec.env != nil {
		env = slices.Clone(svc.spec.env(in))
	}
	// exec uses the last value of a repeated key, so PATH is always this one.
	env = append(env, servicePath)
	cmd := &exec.Cmd{
		Path:        argv[0],
		Args:        argv,
		Env:         env,
		Dir:         dir,
		Stdout:      out,
		Stderr:      out,
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true},
	}
	// The parent closes its copies of these once the child holds its own.
	var fd3, stdoutW, stdoutR *os.File
	if svc.spec.fd3 != nil {
		data, err := svc.spec.fd3(in)
		if err != nil {
			out.Close()
			fail(stateStopped, reasonBadSettings, err)
			return
		}
		fd3, err = pipeHolding(data)
		clear(data)
		if err != nil {
			out.Close()
			fail(stateStopped, reasonStartFailed, err)
			return
		}
		cmd.ExtraFiles = []*os.File{fd3}
	}
	var lineSeen chan struct{}
	if svc.spec.readyLine != "" {
		if stdoutR, stdoutW, err = os.Pipe(); err != nil {
			fd3.Close()
			out.Close()
			fail(stateStopped, reasonStartFailed, err)
			return
		}
		cmd.Stdout = stdoutW
		lineSeen = make(chan struct{})
	}
	err = cmd.Start()
	fd3.Close()
	stdoutW.Close()
	switch {
	case err != nil:
		stdoutR.Close()
		out.Close()
		fail(stateStopped, reasonStartFailed, err)
		return
	case stdoutR != nil:
		// The watcher owns out and stdoutR from here on.
		go watchStdout(stdoutR, out, svc.spec.readyLine, lineSeen)
	default:
		out.Close()
	}
	r := &process{cmd: cmd, pid: cmd.Process.Pid, gen: svc.gen, ports: in.ports, done: make(chan struct{}), lineSeen: lineSeen}
	// The record is written before wait can remove it. Without it, a later
	// host could not stop this process after a crash of this one, so the
	// service does not run without it.
	recordErr := writePidRecord(runDir, svc.name, r.pid, exe)
	go s.wait(svc, r)
	if recordErr != nil {
		fail(stateStopped, reasonStartFailed, fmt.Errorf("record the PID: %w", recordErr))
		go s.stopRun(r)
		return
	}
	log.Printf("%s: started (pid %d)", svc.name, r.pid)
	if svc.name == serviceLocalnet {
		svc.launches++
	}
	svc.run = r
	svc.st = serviceStatus{Service: svc.name, State: stateStarting, Restarts: svc.restarts}
	go s.monitor(svc, r, in)
}

// wait reaps the process of r and applies the restart policy when it exited
// on its own.
func (s *supervisor) wait(svc *service, r *process) {
	err := r.cmd.Wait()
	removePidRecord(filepath.Join(s.paths.Data, "run"), svc.name, r.pid)
	close(r.done)

	s.mu.Lock()
	defer s.mu.Unlock()
	if svc.run != r {
		return
	}
	svc.run = nil
	// After an apply or a restart, the transition starts the next process.
	if svc.gen != r.gen || !svc.on {
		return
	}
	var exitErr *exec.ExitError
	if r.reason == "" && svc.spec.exitReason != nil && errors.As(err, &exitErr) {
		if r.reason = svc.spec.exitReason(exitErr.ExitCode()); r.reason != "" {
			log.Printf("%s: exited (%v): %s, no restart", svc.name, err, r.reason)
		}
	}
	if r.reason != "" {
		svc.st = serviceStatus{Service: svc.name, State: stateStopped, Reason: r.reason, Restarts: svc.restarts}
		return
	}
	d, ok := restartDelay(svc.restarts)
	if !ok {
		log.Printf("%s: exited (%v) after %d restarts: giving up", svc.name, err, svc.restarts)
		svc.st = serviceStatus{Service: svc.name, State: stateStopped, Reason: reasonRestartLimit, Restarts: svc.restarts}
		return
	}
	log.Printf("%s: exited (%v): starting again in %v", svc.name, err, d)
	svc.st = serviceStatus{Service: svc.name, State: stateStarting, Reason: reasonExited, Restarts: svc.restarts}
	gen := svc.gen
	svc.cancelRestart = s.clock.afterFunc(d, func() { s.restartAfterExit(svc, gen) })
}

func (s *supervisor) restartAfterExit(svc *service, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if svc.gen != gen || !svc.on || s.stopping || svc.run != nil {
		return
	}
	svc.cancelRestart = nil
	svc.restarts++
	s.start(svc)
}

// monitor checks a process until it exits or the host stops it. While it
// starts, the host waits until the process owns every picked port and only
// then asks the spec whether it is ready. A process that does not own its
// ports by the deadline stops with port_not_owned. A process that listens
// beyond loopback, at any poll, stops with open_listener. Neither restarts.
// After ready, each guard check stops a process that no longer owns its
// ports with port_not_owned, asks the spec whether the process still serves,
// and forgives earlier restarts once it has run ready for restartDecay.
func (s *supervisor) monitor(svc *service, r *process, in startInput) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-r.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	limit := s.readyDeadline
	if svc.spec.readyDeadline > 0 {
		limit = svc.spec.readyDeadline
	}
	deadline := time.Now().Add(limit)
	ready := false
	behind := false
	var readyAt, nextGuard time.Time
	var wait time.Duration
	for {
		select {
		case <-r.done:
			return
		case <-time.After(wait):
		}
		wait = s.pollEvery
		// Seatbelt cannot refuse a bind on 0.0.0.0, so this check runs at
		// every poll, also after ready.
		if open, err := openListeners(r.pid); err != nil {
			log.Printf("%s: check the listeners: %v", svc.name, err)
		} else if len(open) > 0 {
			log.Printf("%s: listens on %v, beyond loopback", svc.name, open)
			s.stopFor(svc, r, reasonOpenListener)
			return
		}
		if ready {
			if time.Now().Before(nextGuard) {
				continue
			}
			nextGuard = time.Now().Add(s.guardEvery)
			if !ownsPorts(r) {
				log.Printf("%s: no longer owns its ports", svc.name)
				s.stopFor(svc, r, reasonPortNotOwned)
				return
			}
			if svc.spec.healthy != nil && s.checkHealth(ctx, svc, r, in, &behind) {
				return
			}
			s.forgiveRestarts(svc, r, readyAt)
			continue
		}
		if !ownsPorts(r) {
			if time.Now().After(deadline) {
				s.stopFor(svc, r, reasonPortNotOwned)
				return
			}
			continue
		}
		if !printedReadyLine(r) {
			if time.Now().After(deadline) {
				log.Printf("%s: no ready line within %v", svc.name, limit)
				s.stopFor(svc, r, reasonStartFailed)
				return
			}
			continue
		}
		progress, done, reason := 0, true, ""
		if svc.spec.ready != nil {
			progress, done, reason = svc.spec.ready(ctx, in, r.pid)
		}
		if reason != "" {
			s.stopFor(svc, r, reason)
			return
		}
		s.mu.Lock()
		if svc.run != r || svc.gen != r.gen {
			s.mu.Unlock()
			return
		}
		svc.st.Progress = progress
		if done {
			svc.st.State = stateReady
			svc.st.Reason = ""
			svc.st.Addr = serviceAddr(r)
			log.Printf("%s: ready", svc.name)
			ready = true
			readyAt = time.Now()
			nextGuard = readyAt.Add(s.guardEvery)
		}
		s.mu.Unlock()
	}
}

// forgiveRestarts sets the restart count of svc to 0 once its process r has
// run for restartDecay since readyAt, so crashes far apart never reach the
// restart limit.
func (s *supervisor) forgiveRestarts(svc *service, r *process, readyAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if svc.run != r || svc.gen != r.gen || svc.restarts == 0 || time.Since(readyAt) < s.restartDecay {
		return
	}
	log.Printf("%s: ran for %v, earlier restarts no longer count", svc.name, s.restartDecay)
	svc.restarts = 0
	svc.st.Restarts = 0
}

// checkHealth asks the spec whether the ready process r still serves and
// updates the status. It never stops r. It reports whether r is no longer
// the process to watch.
func (s *supervisor) checkHealth(ctx context.Context, svc *service, r *process, in startInput, behind *bool) bool {
	ok := svc.spec.healthy(ctx, in)
	s.mu.Lock()
	defer s.mu.Unlock()
	if svc.run != r || svc.gen != r.gen {
		return true
	}
	switch {
	case ok && *behind:
		log.Printf("%s: caught up", svc.name)
		*behind = false
		svc.st.State, svc.st.Reason, svc.st.Addr = stateReady, "", serviceAddr(r)
	case !ok && !*behind:
		log.Printf("%s: behind", svc.name)
		*behind = true
		svc.st.State, svc.st.Reason, svc.st.Addr = stateStarting, reasonBehind, ""
	}
	return false
}

// printedReadyLine reports whether r printed its spec's ready line, or true
// when the spec has none.
func printedReadyLine(r *process) bool {
	if r.lineSeen == nil {
		return true
	}
	select {
	case <-r.lineSeen:
		return true
	default:
		return false
	}
}

// watchStdout copies a service's stdout to its log and closes seen at the
// first whole line equal to line. It runs until the service closes its
// stdout, and then closes stdout and logFile.
func watchStdout(stdout, logFile *os.File, line string, seen chan<- struct{}) {
	defer stdout.Close()
	defer logFile.Close()
	br := bufio.NewReaderSize(stdout, 4096)
	// atStart is whether the next chunk starts a line.
	atStart, found := true, false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			_, _ = logFile.Write(chunk)
		}
		switch {
		case err == nil:
			if atStart && !found && string(chunk[:len(chunk)-1]) == line {
				found = true
				close(seen)
			}
			atStart = true
		case errors.Is(err, bufio.ErrBufferFull):
			atStart = false
		default:
			return
		}
	}
}

// pipeHolding returns the read end of a new pipe that holds data and whose
// write end is closed, so a reader gets data and then end of file. data
// must fit one pipe write, which then never blocks.
func pipeHolding(data []byte) (*os.File, error) {
	if len(data) > pipeBuf {
		return nil, fmt.Errorf("%d bytes do not fit one pipe write", len(data))
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	_, err = w.Write(data)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// serviceAddr is the loopback address of the first port picked for r.
func serviceAddr(r *process) string {
	if len(r.ports) == 0 {
		return ""
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(r.ports[0]))
}

// ownsPorts reports whether the process of r owns every port picked for it.
func ownsPorts(r *process) bool {
	for _, port := range r.ports {
		if owned, err := ownsListener(r.pid, port); err != nil || !owned {
			return false
		}
	}
	return true
}

// stopFor stops the process of r for reason, with no restart, while r is the
// current process of svc.
func (s *supervisor) stopFor(svc *service, r *process, reason string) {
	s.mu.Lock()
	current := svc.run == r && svc.gen == r.gen
	if current {
		s.failRun(svc, r, reason)
	}
	s.mu.Unlock()
	if current {
		s.stopRun(r)
	}
}

// failRun marks r as stopped for reason, with no restart. The caller holds
// mu and then stops r.
func (s *supervisor) failRun(svc *service, r *process, reason string) {
	log.Printf("%s: stopping (%s)", svc.name, reason)
	r.reason = reason
	svc.st = serviceStatus{Service: svc.name, State: stateStopped, Reason: reason, Restarts: svc.restarts}
}

// stopRun sends TERM to the process group of r, waits up to the grace for the
// process to exit, and then sends KILL to the group.
func (s *supervisor) stopRun(r *process) {
	if r == nil {
		return
	}
	select {
	case <-r.done:
		return
	default:
	}
	_ = syscall.Kill(-r.pid, syscall.SIGTERM)
	select {
	case <-r.done:
	case <-time.After(s.grace):
	}
	// KILL also reaches what is left of the group after its leader exited.
	_ = syscall.Kill(-r.pid, syscall.SIGKILL)
	select {
	case <-r.done:
	case <-time.After(s.grace):
		log.Printf("process %d did not exit after KILL", r.pid)
	}
}

// stopAll stops every service and refuses later applies. A concurrent call
// waits until the first one has stopped everything.
func (s *supervisor) stopAll() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopping = true
		var runs []*process
		for _, svc := range s.services {
			svc.gen++
			svc.on = false
			svc.req = applyRequest{}
			if svc.cancelRestart != nil {
				svc.cancelRestart()
				svc.cancelRestart = nil
			}
			if svc.run != nil {
				runs = append(runs, svc.run)
				svc.run = nil
			}
			svc.st = serviceStatus{Service: svc.name, State: stateOff}
		}
		s.mu.Unlock()

		var wg sync.WaitGroup
		for _, r := range runs {
			wg.Go(func() { s.stopRun(r) })
		}
		// A transition may be stopping a process it took before stopping
		// was set.
		for _, svc := range s.services {
			wg.Go(func() {
				svc.ops.Lock()
				svc.ops.Unlock()
			})
		}
		wg.Wait()
	})
}

// snapshot returns the status of every service the host runs.
func (s *supervisor) snapshot() []serviceStatus {
	s.mu.Lock()
	var out []serviceStatus
	var specs []serviceSpec
	for _, name := range serviceOrder {
		if svc, ok := s.services[name]; ok {
			status := svc.st
			status.Generation = svc.launches
			out = append(out, status)
			specs = append(specs, svc.spec)
		}
	}
	s.mu.Unlock()
	// Specs do not change, and the file checks need no lock.
	for i, spec := range specs {
		if spec.checkpointCached != nil {
			out[i].CheckpointCached = spec.checkpointCached(s.paths)
		}
	}
	return out
}

// sameApply compares two applies, the detector key by value.
func sameApply(a, b applyRequest) bool {
	ak, bk := a.DetectorKey, b.DetectorKey
	ad, bd := a.DocreaderKey, b.DocreaderKey
	a.DetectorKey, b.DetectorKey, a.DocreaderKey, b.DocreaderKey = nil, nil, nil, nil
	return a == b && sameSecret(ak, bk) && sameSecret(ad, bd)
}

// sameSecret compares two credentials in constant time.
func sameSecret(a, b secret) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || subtle.ConstantTimeCompare([]byte(*a), []byte(*b)) == 1
}

// portHeld reports whether a process accepts connections on 127.0.0.1:port.
// The host may not bind a fixed port (archtest helperhost-listener), so it
// checks with a connection, which a listener on 127.0.0.1 or on every
// address accepts. A port it cannot reach counts as free, and a service that
// then cannot bind it exits into the restart policy.
func portHeld(port int) bool {
	ctx, cancel := context.WithTimeout(context.Background(), portCheckTimeout)
	defer cancel()
	conn, err := dialLoopback(ctx, port)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// bundledProgram returns the real path of the executable at path.
func bundledProgram(path string) (string, error) {
	exe, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(exe)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not an executable file", filepath.Base(path))
	}
	return exe, nil
}

// ownerOnlyDir creates dir if needed and makes it owner-only. A service can
// write in its own folder, so it can put a link where the host expects one of
// its folders, and the host has no sandbox. A link at dir is refused, and the
// mode is set on the folder the host opened without following a link.
// Callers make each folder from the data folder down, so a link above dir was
// refused by an earlier call, and no process of the service runs meanwhile.
func ownerOnlyDir(dir string) error {
	st, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	case err != nil:
		return err
	case st.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a link, not a folder", filepath.Base(dir))
	case !st.IsDir():
		return fmt.Errorf("%s is not a folder", filepath.Base(dir))
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Chmod(0o700)
}

// openAppend opens path for appending, owner-only.
func openAppend(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
