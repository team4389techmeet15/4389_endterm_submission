package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"accesslayer/internal/app"
)

// The phone has no helper host: an app cannot start other programs (docs/design/mobile.md,
// section 3). mobileHost answers the desktop host's protocol (cmd/helperhost/protocol.go)
// inside the process, over a pipe, so internal/app starts, watches and uses the included Tor,
// Helios and privacy detector exactly as on desktop. They run in this process (mobile/native).
// Every other service reports not_bundled.
//
// As with the desktop host, the lease ending stops every service.

const (
	hostStateOff      = "off"
	hostStateStarting = "starting"
	hostStateReady    = "ready"
	hostStateStopped  = "stopped"
	hostStateMissing  = "missing"

	hostReasonStartFailed = "start_failed"
	hostReasonNotBundled  = "not_bundled"

	maxHostRequestLine = 64 << 10
)

// torEngine is the included Tor. On iOS it is Arti in this process (tor_ios.go).
type torEngine interface {
	// start starts Tor with its state and cache folders and returns at once.
	start(stateDir, cacheDir string) error
	// status reports the state and, once ready, the SOCKS5 port.
	status() (state serviceState, port uint16, percent int)
	stop()
}

// heliosEngine is the included Helios. On iOS it runs in this process (helios_ios.go).
type heliosEngine interface {
	// start starts Helios for Sepolia and returns at once. checkpoint is "" when Helios has
	// a cached one.
	start(dataDir, execution, consensus, checkpoint string) error
	// status reports the state and, while ready, the RPC port.
	status() (state serviceState, port uint16)
	stop()
}

// detectorEngine is the included privacy detector. On iOS it runs in this process
// (detector_ios.go) and answers the desktop helper's protocol on loopback.
type detectorEngine interface {
	// start starts it with its model folder and the session key, and returns at once.
	start(modelDir, keyHex string) error
	// status reports the state and, once the model is loaded, the port.
	status() (state serviceState, port uint16)
	stop()
}

type serviceState int

const (
	stateOff serviceState = iota
	stateStarting
	stateReady
	stateFailed
)

type mobileHost struct {
	tor      torEngine
	helios   heliosEngine
	detector detectorEngine
	dataDir  string
	// detectorDir is the folder of the detector's model in the app bundle, or "" when the
	// build has none.
	detectorDir string

	mu     sync.Mutex
	leased bool
	// on holds the last apply of each service the app turned on. Tor and Helios run.
	on map[app.ServiceName]applyReq
	// gen counts each service's starts, so the app sees a restart.
	gen map[app.ServiceName]uint64
}

func newMobileHost(tor torEngine, helios heliosEngine, detector detectorEngine, dataDir, detectorDir string) *mobileHost {
	return &mobileHost{tor: tor, helios: helios, detector: detector, dataDir: dataDir, detectorDir: detectorDir,
		on: map[app.ServiceName]applyReq{}, gen: map[app.ServiceName]uint64{}}
}

// OpenHelperHost has nothing to open: the host runs in this process.
func (h *mobileHost) OpenHelperHost() error { return nil }

// ConnectHelperHost starts a lease over an in-process pipe.
func (h *mobileHost) ConnectHelperHost() (io.ReadWriteCloser, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.leased {
		return nil, app.ErrHelperHostBusy
	}
	h.leased = true
	appSide, hostSide := net.Pipe()
	go h.serve(hostSide)
	return appSide, nil
}

type hostReq struct {
	ID    uint64          `json:"id"`
	Nonce string          `json:"nonce"`
	Op    string          `json:"op"`
	Svc   app.ServiceName `json:"service"`
	Apply *applyReq       `json:"apply"`
}

// applyReq is the part of the host's apply that the phone uses. The relay session tokens
// are local permissions, never logged.
type applyReq struct {
	Service     app.ServiceName `json:"service"`
	On          bool            `json:"on"`
	ExecToken   string          `json:"execToken"`
	BeaconToken string          `json:"beaconToken"`
	Checkpoint  string          `json:"checkpoint"`
	DetectorKey string          `json:"detectorKey"`
}

type hostResp struct {
	ID       uint64                  `json:"id"`
	OK       bool                    `json:"ok"`
	Code     string                  `json:"code,omitempty"`
	Services []app.HostServiceStatus `json:"services,omitempty"`
	Nonce    string                  `json:"nonce,omitempty"`
}

func (h *mobileHost) serve(conn net.Conn) {
	defer h.endLease(conn)
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return
	}
	nonce := hex.EncodeToString(raw[:])
	enc := json.NewEncoder(conn)
	if enc.Encode(hostResp{OK: true, Nonce: nonce}) != nil {
		return
	}
	r := bufio.NewReaderSize(conn, 4096)
	leased := false
	for {
		line, err := readHostRequestLine(r)
		if err != nil {
			return
		}
		var req hostReq
		if json.Unmarshal(line, &req) != nil {
			return
		}
		resp := hostResp{ID: req.ID, OK: true}
		switch {
		case req.Nonce != nonce:
			resp = hostResp{ID: req.ID, Code: "forbidden"}
		case !leased && req.Op != "lease":
			resp = hostResp{ID: req.ID, Code: "bad_request"}
		case req.Op == "lease":
			leased = true
		case req.Op == "status":
			resp.Services = h.services()
		case req.Op == "apply" && req.Apply != nil:
			if code := h.apply(*req.Apply); code != "" {
				resp = hostResp{ID: req.ID, Code: code}
			}
		case req.Op == "restart":
			if code := h.restart(req.Svc); code != "" {
				resp = hostResp{ID: req.ID, Code: code}
			}
		default:
			// open_browser and anything else: the phone has no wallet browser (DA-83).
			resp = hostResp{ID: req.ID, Code: "bad_request"}
		}
		if enc.Encode(resp) != nil {
			return
		}
	}
}

func readHostRequestLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > maxHostRequestLine+1 {
			return nil, errors.New("host request too long")
		}
		switch {
		case err == nil:
			return line[:len(line)-1], nil
		case errors.Is(err, bufio.ErrBufferFull):
		default:
			return nil, err
		}
	}
}

// endLease stops every service, as the desktop host does when its lease ends.
func (h *mobileHost) endLease(conn net.Conn) {
	_ = conn.Close()
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.on {
		h.stopLocked(s)
	}
	h.on = map[app.ServiceName]applyReq{}
	h.leased = false
}

func knownService(s app.ServiceName) bool {
	for _, k := range app.AllServices {
		if s == k {
			return true
		}
	}
	return false
}

func (h *mobileHost) apply(a applyReq) string {
	if !knownService(a.Service) {
		return "unknown_service"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	last, running := h.on[a.Service]
	if !a.On {
		if running {
			h.stopLocked(a.Service)
			delete(h.on, a.Service)
		}
		return ""
	}
	if running && last == a {
		return ""
	}
	if running {
		h.stopLocked(a.Service)
	}
	if err := h.startLocked(a); err != nil {
		delete(h.on, a.Service)
		return "bad_settings"
	}
	h.on[a.Service] = a
	return ""
}

func (h *mobileHost) restart(s app.ServiceName) string {
	if !knownService(s) {
		return "unknown_service"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	a, running := h.on[s]
	if !running {
		return ""
	}
	h.stopLocked(s)
	if err := h.startLocked(a); err != nil {
		return "bad_settings"
	}
	return ""
}

// startLocked starts a service the phone runs. The others need no start: their status
// says not_bundled.
func (h *mobileHost) startLocked(a applyReq) error {
	var err error
	switch a.Service {
	case app.ServiceTor:
		err = h.startTorLocked()
	case app.ServiceHelios:
		err = h.startHeliosLocked(a)
	case app.ServiceDetector:
		err = h.startDetectorLocked(a)
	default:
		return nil
	}
	if err == nil {
		h.gen[a.Service]++
	}
	return err
}

func (h *mobileHost) stopLocked(s app.ServiceName) {
	switch s {
	case app.ServiceTor:
		h.tor.stop()
	case app.ServiceHelios:
		h.helios.stop()
	case app.ServiceDetector:
		h.detector.stop()
	}
}

// startDetectorLocked starts the detector with the app's session key for this run, as the
// desktop host starts its helper. A build without the model refuses.
func (h *mobileHost) startDetectorLocked(a applyReq) error {
	if h.detectorDir == "" {
		return errors.New("this build has no detector model")
	}
	if len(a.DetectorKey) != 64 || !lowerHex32(a.DetectorKey[:32]) || !lowerHex32(a.DetectorKey[32:]) {
		return errors.New("the detector key must be 64 lowercase hex digits")
	}
	return h.detector.start(h.detectorDir, a.DetectorKey)
}

// startTorLocked starts Arti with owner-only folders in the app's data folder. Arti keeps
// its directory cache there, so a later start takes seconds.
func (h *mobileHost) startTorLocked() error {
	state := filepath.Join(h.dataDir, "tor", "state")
	cache := filepath.Join(h.dataDir, "tor", "cache")
	for _, d := range []string{filepath.Dir(state), state, cache} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	return h.tor.start(state, cache)
}

// relayPort is the app's loopback relay (internal/chain/relay), which Helios reads through,
// as on desktop (cmd/helperhost/helios.go).
const relayPort = 42872

// heliosCheckpointSize is the size of Helios's checkpoint cache, a raw 32-byte block root
// (cmd/helperhost/helios.go).
const heliosCheckpointSize = 32

func (h *mobileHost) heliosData() string { return filepath.Join(h.dataDir, "helios", "data") }

// heliosCheckpointCached reports whether Helios holds a checkpoint cache it will use.
func (h *mobileHost) heliosCheckpointCached() bool {
	st, err := os.Lstat(filepath.Join(h.heliosData(), "checkpoint"))
	return err == nil && st.Mode().IsRegular() && st.Size() == heliosCheckpointSize
}

// startHeliosLocked starts Helios for Sepolia with the app's two relay sessions. It starts
// from its cached checkpoint, or else from the checkpoint the app checked; with neither it
// does not start, as on desktop.
func (h *mobileHost) startHeliosLocked(a applyReq) error {
	if !lowerHex32(a.ExecToken) || !lowerHex32(a.BeaconToken) {
		return errors.New("helios session tokens must be 32 lowercase hex digits")
	}
	checkpoint := ""
	if !h.heliosCheckpointCached() {
		if a.Checkpoint == "" {
			return errors.New("no cached checkpoint and no checked checkpoint")
		}
		checkpoint = a.Checkpoint
	}
	data := h.heliosData()
	for _, d := range []string{filepath.Dir(data), data} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	relay := "http://127.0.0.1:" + strconv.Itoa(relayPort)
	return h.helios.start(data, relay+"/h/"+a.ExecToken, relay+"/b/"+a.BeaconToken, checkpoint)
}

func lowerHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'f') {
			return false
		}
	}
	return true
}

// services is the status reply: one row for each service that is on.
func (h *mobileHost) services() []app.HostServiceStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []app.HostServiceStatus
	for _, s := range app.AllServices {
		if _, on := h.on[s]; !on {
			continue
		}
		st := app.HostServiceStatus{Service: s, Generation: h.gen[s]}
		var state serviceState
		var port uint16
		pct := 0
		switch s {
		case app.ServiceTor:
			state, port, pct = h.tor.status()
		case app.ServiceHelios:
			state, port = h.helios.status()
			st.CheckpointCached = h.heliosCheckpointCached()
		case app.ServiceDetector:
			if h.detectorDir == "" {
				out = append(out, app.HostServiceStatus{Service: s, State: hostStateMissing, Reason: hostReasonNotBundled})
				continue
			}
			state, port = h.detector.status()
		default:
			out = append(out, app.HostServiceStatus{Service: s, State: hostStateMissing, Reason: hostReasonNotBundled})
			continue
		}
		switch state {
		case stateReady:
			if port == 0 {
				st.State = hostStateStarting
				break
			}
			st.State = hostStateReady
			if s == app.ServiceTor {
				st.Progress = 100
			}
			st.Addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
		case stateStarting:
			st.State, st.Progress = hostStateStarting, pct
		case stateFailed:
			st.State, st.Reason = hostStateStopped, hostReasonStartFailed
		default:
			st.State = hostStateOff
		}
		out = append(out, st)
	}
	return out
}
