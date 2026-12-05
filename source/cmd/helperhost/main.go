//go:build darwin

// Command helperhost is the unsandboxed helper host, bundled in the app at
// Contents/Helpers/AccessLayer Helpers.app. The sandboxed app opens it with
// NSWorkspace and holds one lease connection on a Unix socket in the app's
// container. The host runs only inside an app whose seal holds, and serves
// only a peer whose code signature is valid, whose cdhash equals the app's
// main program and which runs from that app. When the lease closes, the host
// stops every service and exits.
package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const (
	// maxLogSize is the size past which the host starts its log again.
	maxLogSize = 1 << 20
	// claimWindow is how long a new host waits for the app's lease.
	claimWindow = 60 * time.Second
)

func main() {
	os.Exit(run())
}

func run() int {
	log.SetPrefix(fmt.Sprintf("helperhost[%d] ", os.Getpid()))
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		log.Printf("find the host executable: %v", err)
		return 1
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Printf("find the home folder: %v", err)
		return 1
	}
	p, err := pathsFor(exe, home)
	if err != nil {
		log.Printf("paths: %v", err)
		return 1
	}
	if p.Data, err = realDataFolder(p.Data); err != nil {
		log.Printf("data folder: %v", err)
		return 1
	}
	if f, err := openLog(filepath.Join(p.Data, "logs", "helperhost.log")); err != nil {
		log.Printf("open the log: %v", err)
	} else {
		log.SetOutput(f)
	}
	// exe has no links left, so app is the real path that SecCodeCopyPath
	// gives for the app's own process.
	app := filepath.Dir(p.MainContents)
	ln, want, err := hostStart{
		lock:    func() (*os.File, error) { return lockSocket(p.Socket, 15*time.Second) },
		seal:    func() error { return checkAppSeal(app) },
		cdhash:  func() ([]byte, error) { return bundleCDHash(app) },
		orphans: func() { stopOrphans(filepath.Join(p.Data, "run")) },
		listen:  func(lock *os.File) (net.Listener, error) { return listenLocked(p.Socket, lock) },
	}.run()
	if err != nil {
		log.Printf("%v", err)
		return 1
	}
	sup := newSupervisor(p, allSpecs(), realClock{})
	exit := func(code int) {
		_ = os.Remove(p.Socket)
		log.Printf("exiting")
		os.Exit(code)
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go stopOnSignal(sigs, sup, exit)
	go housekeepLoop(sup)
	log.Printf("waiting for the lease")
	srv := &leaseServer{verify: verifyPeer(want, app), sup: sup, exit: exit, claimWait: claimWindow, browser: browserLauncher{home: home}}
	srv.serve(ln)
	return 1
}

// hostStart holds the steps of the host's start, in the order that run
// takes them.
type hostStart struct {
	lock    func() (*os.File, error)
	seal    func() error
	cdhash  func() ([]byte, error)
	orphans func()
	listen  func(lock *os.File) (net.Listener, error)
}

// run starts the host and returns its listener and the app's cdhash. It
// takes the socket lock first, so an extra host instance exits at the lock
// and never hashes the whole app. It checks the seal and reads the cdhash
// before it serves any socket.
func (h hostStart) run() (net.Listener, []byte, error) {
	lock, err := h.lock()
	if err != nil {
		return nil, nil, fmt.Errorf("listen: %w", err)
	}
	// A copy of the app keeps its main program, and so its cdhash, with other
	// programs and files around it. The host runs only inside an app whose
	// seal holds.
	if err := h.seal(); err != nil {
		lock.Close()
		return nil, nil, fmt.Errorf("the app around this host fails its signature check: %w", err)
	}
	want, err := h.cdhash()
	if err != nil {
		lock.Close()
		return nil, nil, fmt.Errorf("read the app's cdhash: %w", err)
	}
	// The lock proves that no other host runs, so every recorded service is
	// an orphan. They stop before the app can reach this host.
	h.orphans()
	ln, err := h.listen(lock)
	if err != nil {
		return nil, nil, fmt.Errorf("listen: %w", err)
	}
	return ln, want, nil
}

// allSpecs lists every service this host runs.
func allSpecs() map[string]serviceSpec {
	return map[string]serviceSpec{
		serviceTor:       torSpec(),
		serviceSim:       simSpec(),
		serviceLocalnet:  localnetSpec(),
		serviceHelios:    heliosSpec(),
		serviceDetector:  detectorSpec(),
		serviceDocreader: docreaderSpec(),
	}
}

// stopOnSignal stops every service and exits at the first signal on sigs.
// Services run in their own process groups, so a signal to the host does
// not reach them.
func stopOnSignal(sigs <-chan os.Signal, sup supervisorAPI, exit func(int)) {
	sig := <-sigs
	log.Printf("%v: stopping every service", sig)
	sup.stopAll()
	exit(0)
}

// openLog opens the host log at path, owner-only, and empties it first once
// it is past maxLogSize. The UI never shows this file.
func openLog(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	flags := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	if st, err := os.Stat(path); err == nil && st.Size() > maxLogSize {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
