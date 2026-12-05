package app

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/store"
	"accesslayer/internal/store/executionstore"
)

// The app tells the helper host which bundled services to run (design 3.3,
// 5.5). One background worker applies the saved modes: at startup, after a
// change of the active network, and after the host opens again. Only the
// worker opens the host. Each operation reads the services' addresses from
// one host snapshot at the time of use (design 5.3), on the lease that the
// worker holds, so a host that does not start never stalls an operation.

// serviceWatchInterval is how often the worker reads a snapshot while a
// service runs, so a host that exits is opened again.
const serviceWatchInterval = 2 * time.Second

// attachHelperHost gives the API its helper host client.
func (a *API) attachHelperHost(port HelperHostPort, wait time.Duration) {
	a.helperHost = newHostClient(port, wait)
	a.helperHost.onReopen(a.servicesReopened)
}

// servicePlans is the apply each service needs now. A service that the app
// does not run gets an off apply that carries only its name, because the host
// refuses an off apply with any other field.
func (a *API) servicePlans(ctx context.Context) (map[ServiceName]ServiceApply, error) {
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return nil, err
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return nil, err
	}
	det, err := a.store.GetDetectorConfig(ctx)
	if err != nil {
		return nil, err
	}
	plans := make(map[ServiceName]ServiceApply, len(hostServices))
	for _, s := range hostServices {
		plans[s] = ServiceApply{Service: s}
	}
	if settings.TorMode == store.ModeIncluded {
		plans[ServiceTor] = ServiceApply{Service: ServiceTor, On: true}
	}
	if cfg.SimMode == store.ModeIncluded {
		plans[ServiceSim] = ServiceApply{Service: ServiceSim, On: true, ChainID: uint64(a.simChainID(ctx, settings))}
	}
	if det.Mode == store.ModeIncluded {
		plans[ServiceDetector] = ServiceApply{Service: ServiceDetector, On: true, DetectorKey: a.detectorKey}
	}
	if a.docreaderWanted.Load() {
		plans[ServiceDocreader] = ServiceApply{Service: ServiceDocreader, On: true, DocreaderKey: a.docreaderKey}
	}
	active, hasActive := a.activeProfile(ctx, settings)
	plans[ServiceLocalnet] = a.localnetPlan(cfg, active, hasActive)
	plans[ServiceHelios] = a.heliosPlan(cfg, active, hasActive)
	return plans, nil
}

// simChainID is the chain the simulator forks: the active network's, or
// Sepolia when no network is active (design 6.2).
func (a *API) simChainID(ctx context.Context, settings store.Settings) core.ChainID {
	if settings.ActiveRPCID == "" {
		return core.Sepolia
	}
	p, err := a.store.GetRPCProfile(ctx, settings.ActiveRPCID)
	if err != nil || p.ChainID.Validate() != nil {
		return core.Sepolia
	}
	return p.ChainID
}

// syncServices applies each plan whose request changed since its last
// successful apply. It first opens or closes Helios's relay sessions, which
// can read the network, so that work never holds serviceMu.
func (a *API) syncServices(ctx context.Context) error {
	a.prepareHelios(ctx)
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	return a.syncServicesLocked(ctx)
}

// syncServicesLocked is syncServices for a caller that holds serviceMu.
func (a *API) syncServicesLocked(ctx context.Context) error {
	if a.helperHost == nil || a.store == nil || a.executionStore == nil {
		return nil
	}
	plans, err := a.servicePlans(ctx)
	if err != nil {
		a.servicesStale = true
		return err
	}
	if a.appliedPlans == nil {
		a.appliedPlans = make(map[ServiceName]ServiceApply, len(AllServices))
	}
	var first error
	for _, s := range hostServices {
		p := plans[s]
		if last, ok := a.appliedPlans[s]; ok && last == p {
			continue
		}
		if s == ServiceLocalnet && a.appliedPlans[s].ForkMode {
			if snap, err := a.helperHost.LeasedSnapshot(ctx); err == nil {
				if err := a.saveLocalnetCopyLocked(ctx, snap); err != nil {
					if first == nil {
						first = err
					}
					continue
				}
			}
			a.closeLocalnetCopyLocked()
			a.clearLocalnetCopyFailureLocked()
		}
		if err := a.helperHost.Apply(ctx, p); err != nil {
			delete(a.appliedPlans, s)
			if first == nil {
				first = err
			}
			if !isRefusal(err) {
				// The host cannot be reached, so the other applies would fail too.
				break
			}
			continue
		}
		a.appliedPlans[s] = p
		delete(a.limitRestarted, s)
	}
	a.servicesStale = first != nil
	return first
}

// restartAtLimit sends one restart for each service that the app runs and that
// stopped at restart_limit. After a crash the host keeps the plan, so an equal
// apply does nothing, and without this the service stays stopped. A service
// that reaches the limit again stays stopped until its plan changes or the user
// presses Restart.
func (a *API) restartAtLimit(ctx context.Context, snap HostSnapshot) {
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	for _, s := range AllServices {
		st, ok := snap.Services[s]
		if !ok || st.State != "stopped" || st.Reason != "restart_limit" {
			continue
		}
		if p, applied := a.appliedPlans[s]; !applied || !p.On || a.limitRestarted[s] {
			continue
		}
		if a.limitRestarted == nil {
			a.limitRestarted = make(map[ServiceName]bool, len(AllServices))
		}
		// Marked before the request, so a failed request is not sent again at each tick.
		a.limitRestarted[s] = true
		_ = a.helperHost.Restart(ctx, s)
	}
}

// servicesReopened runs after the helper host opens again. A new host runs
// no service, so every plan is applied again.
func (a *API) servicesReopened() {
	a.serviceMu.Lock()
	clear(a.appliedPlans)
	clear(a.limitRestarted)
	a.closeLocalnetCopyLocked()
	a.clearLocalnetCopyFailureLocked()
	a.servicesStale = true
	a.serviceMu.Unlock()
	a.kickServices()
}

// kickServices asks the worker to sync the services soon. It does nothing
// when the worker does not run.
func (a *API) kickServices() {
	select {
	case a.serviceKick <- struct{}{}:
	default:
	}
}

// SyncStartupServices starts the service worker, which applies the saved
// modes, and returns at once, so app startup does not wait for the helper
// host (design 5.5). It is a function, not an *API method, so it is not an
// IPC method (DA-03).
func SyncStartupServices(lifetime context.Context, a *API) {
	if a == nil {
		return
	}
	// A hosted default model saved before protection was always on gets it now, and so does a
	// payment check saved as Off before Off was removed. Only the modes are saved here; the
	// service worker applies them, so startup does not wait on the helper host.
	a.repairHostedDetector(lifetime, false)
	a.repairPaymentCheck(lifetime, false)
	if a.helperHost == nil || a.servicesCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(lifetime)
	a.servicesCancel = cancel
	a.servicesDone = make(chan struct{})
	a.kickServices()
	go func() {
		defer close(a.servicesDone)
		a.runServiceWatcher(ctx)
	}()
}

// stopServices stops the worker and ends the lease, which makes the host
// stop every service and exit.
func (a *API) stopServices() {
	if a.servicesCancel != nil {
		a.servicesCancel()
	}
	if a.servicesDone != nil {
		<-a.servicesDone
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.saveLocalnetCopy(ctx)
	_ = a.helperHost.Close()
	a.serviceMu.Lock()
	a.closeLocalnetCopyLocked()
	a.serviceMu.Unlock()
	a.helios.set(nil, heliosBlockNone, heliosKey{}, time.Time{})
}

// runServiceWatcher syncs the services when kicked. While a service is
// included, it also reads one snapshot every interval, which opens a host
// that exited, and syncs again when a service address changed or the last
// sync failed.
func (a *API) runServiceWatcher(ctx context.Context) {
	every := a.serviceWatchEvery
	if every <= 0 {
		every = serviceWatchInterval
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	var addrs map[ServiceName]string
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.serviceKick:
			_ = a.syncServices(ctx)
			a.syncLocalnetCopy(ctx)
			continue
		case <-tick.C:
		}
		if !a.anyServiceIncluded(ctx) {
			continue
		}
		snap, err := a.helperHost.Snapshot(ctx)
		if err != nil {
			continue
		}
		now := serviceAddrs(snap)
		changed := addrs != nil && !maps.Equal(now, addrs)
		addrs = now
		a.serviceMu.Lock()
		stale := a.servicesStale
		a.serviceMu.Unlock()
		if changed || stale || a.heliosNeedsPrep(ctx, snap) {
			_ = a.syncServices(ctx)
		}
		a.syncLocalnetCopy(ctx)
		a.restartAtLimit(ctx, snap)
	}
}

// heliosNeedsPrep reports whether Helios's sessions need another try: after a
// failure that can pass, when the Tor address in snap is not the one the
// sessions use, or when Helios lost its cached checkpoint and the sessions
// carry none. It compares with the sessions themselves, so a Tor restart that
// lands before the worker's first snapshot is not missed.
func (a *API) heliosNeedsPrep(ctx context.Context, snap HostSnapshot) bool {
	if a.helios.retryDue(a.clock()) {
		return true
	}
	sess, ok := a.helios.current()
	if !ok {
		if a.helios.currentBlock() != heliosBlockTor {
			return false
		}
		_, err := a.torSOCKS(ctx, snap)
		return err == nil
	}
	tor, err := a.torSOCKS(ctx, snap)
	if err != nil || tor != sess.key.tor {
		return true
	}
	return sess.checkpoint == "" && !snap.Services[ServiceHelios].CheckpointCached
}

func serviceAddrs(snap HostSnapshot) map[ServiceName]string {
	out := make(map[ServiceName]string, len(snap.Services))
	for name, s := range snap.Services {
		out[name] = s.Addr
	}
	return out
}

// anyServiceIncluded reports whether the user has any service in mode
// included. With none, the app does not open the helper host.
func (a *API) anyServiceIncluded(ctx context.Context) bool {
	if a.docreaderWanted.Load() {
		return true
	}
	if a.store == nil || a.executionStore == nil {
		return false
	}
	settings, err := a.store.GetSettings(ctx)
	if err != nil {
		return false
	}
	cfg, err := a.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		return false
	}
	det, err := a.store.GetDetectorConfig(ctx)
	if err != nil {
		return false
	}
	active, hasActive := a.activeProfile(ctx, settings)
	return anyIncluded(settings, cfg, det) || a.localnetOn(cfg, active, hasActive)
}

// serviceSnapshot reads one host snapshot for an operation, so every service
// address the operation uses comes from the same reply. With no helper host,
// with no service included, or with no lease held, it is empty, and no
// service in it is ready. It never opens or waits for the host.
func (a *API) serviceSnapshot(ctx context.Context) HostSnapshot {
	if a.helperHost == nil || !a.anyServiceIncluded(ctx) {
		return HostSnapshot{}
	}
	snap, err := a.helperHost.LeasedSnapshot(ctx)
	if err != nil {
		return HostSnapshot{}
	}
	return snap
}

// simAnvilURL is the simulator's address for one operation: the bundled
// simulator's address from snap while it is ready, the user's own simulator,
// or "" when the simulator is off. A bundled simulator that is not ready gives
// simulator_not_ready.
func (a *API) simAnvilURL(_ context.Context, cfg executionstore.ExecutionConfig, snap HostSnapshot) (string, error) {
	switch cfg.SimMode {
	case store.ModeIncluded:
		st := snap.Services[ServiceSim]
		if st.State == "ready" && egress.ValidateLoopbackAddr(st.Addr) == nil {
			return "http://" + st.Addr, nil
		}
		return "", errSimulatorNotReady
	case store.ModeOwn:
		return cfg.SimAnvilURL, nil
	default:
		return "", nil
	}
}

var errSimulatorNotReady = NewError("simulator_not_ready", "The payment simulator on this Mac is not ready yet. Wait a moment and try again.")

// RowState is what a status row or a service shows. Host states and reason
// codes never reach the UI; only this file turns them into words.
type RowState string

const (
	RowReady      RowState = "ready"
	RowStarting   RowState = "starting"
	RowNeedsSetup RowState = "needs_setup"
	RowStopped    RowState = "stopped"
	// RowSetUp is a row the app has no check for. Such a row never says ready.
	RowSetUp RowState = "set_up"
	// RowNotAnswering and RowNotTrusted are the states of the user's own
	// detector when its live check fails: it does not answer, or it fails the
	// key or the model check.
	RowNotAnswering RowState = "not_answering"
	RowNotTrusted   RowState = "not_trusted"
)

// SettingsSection names a section of Settings, the target of a Fix link.
type SettingsSection string

const (
	SectionAssistant SettingsSection = "assistant"
	SectionPrivacy   SettingsSection = "privacy"
	SectionNetwork   SettingsSection = "network"
	// SectionWallet opens the Wallet page, where the wallet browser is chosen.
	SectionWallet   SettingsSection = "wallet"
	SectionSecurity SettingsSection = "security"
	// SectionChecks is Privacy and checks: Tor, the payment simulator and chain data verification.
	SectionChecks SettingsSection = "checks"
)

// StatusRow is one row of the Status section. Area is assistant, privacy,
// network, wallet or payment_checks.
type StatusRow struct {
	Area    string          `json:"area"`
	State   RowState        `json:"state"`
	Message string          `json:"message"`
	Section SettingsSection `json:"section"`
}

// ServiceView is one bundled service under Advanced.
type ServiceView struct {
	Service    ServiceName       `json:"service"`
	Mode       store.ServiceMode `json:"mode"`
	OwnAddr    string            `json:"ownAddr"`
	State      RowState          `json:"state"`
	Message    string            `json:"message"`
	Progress   int               `json:"progress"`
	CanRestart bool              `json:"canRestart"`
}

// GetStatusRequest has no fields.
type GetStatusRequest struct{}

// GetStatusResponse is the Status section and the service controls.
type GetStatusResponse struct {
	Rows           []StatusRow                 `json:"rows"`
	Services       []ServiceView               `json:"services"`
	LocalnetMode   executionstore.LocalnetMode `json:"localnetMode,omitempty"`
	LocalnetPort   int                         `json:"localnetPort,omitempty"`
	LocalnetNotice string                      `json:"localnetNotice,omitempty"`
}

// RestartServiceRequest names the bundled service to start again.
type RestartServiceRequest struct {
	Service ServiceName `json:"service"`
}

// SetServiceModeRequest sets who runs a service. OwnAddr is read only in mode
// own: a loopback Tor address, a loopback simulator origin, or the loopback
// address of the user's own detector. Helios in mode own uses the active
// network's light client and takes no address.
type SetServiceModeRequest struct {
	Service ServiceName       `json:"service"`
	Mode    store.ServiceMode `json:"mode"`
	OwnAddr string            `json:"ownAddr,omitempty"`
}

// statusInputs is everything one status view is built from, with at most one
// host snapshot.
type statusInputs struct {
	settings store.Settings
	cfg      executionstore.ExecutionConfig
	det      store.DetectorConfig
	snap     HostSnapshot
	// hostErr says why there is no snapshot while a service is included.
	hostErr error
	// chain is the active network's chain, or 0 with none.
	chain core.ChainID
	// localnetOn says the local test network runs: its network is active.
	localnetOn bool
}

func anyIncluded(settings store.Settings, cfg executionstore.ExecutionConfig, det store.DetectorConfig) bool {
	return settings.TorMode == store.ModeIncluded || cfg.SimMode == store.ModeIncluded ||
		cfg.HeliosMode == store.ModeIncluded || det.Mode == store.ModeIncluded
}

// GetStatus reports the status rows and every service from one host snapshot.
func (a *API) GetStatus(ctx context.Context, _ GetStatusRequest) (GetStatusResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetStatusResponse{}, err
	}
	return a.status(ctx)
}

func (a *API) status(ctx context.Context) (GetStatusResponse, error) {
	var in statusInputs
	var err error
	if in.settings, err = a.store.GetSettings(ctx); err != nil {
		return GetStatusResponse{}, err
	}
	if in.cfg, err = a.executionStore.GetExecutionConfig(ctx); err != nil {
		return GetStatusResponse{}, err
	}
	if in.det, err = a.store.GetDetectorConfig(ctx); err != nil {
		return GetStatusResponse{}, err
	}
	active, hasActive := a.activeProfile(ctx, in.settings)
	if hasActive {
		in.chain = active.ChainID
	}
	in.localnetOn = a.localnetOn(in.cfg, active, hasActive)
	if anyIncluded(in.settings, in.cfg, in.det) || in.localnetOn {
		if a.helperHost == nil {
			in.hostErr = ErrNoHelperHost
		} else {
			in.snap, in.hostErr = a.helperHost.LeasedSnapshot(ctx)
		}
	}
	resp := GetStatusResponse{
		Services:     make([]ServiceView, 0, len(AllServices)),
		LocalnetMode: in.cfg.LocalnetMode, LocalnetPort: in.cfg.LocalnetPort,
	}
	if in.cfg.LocalnetMode == executionstore.LocalnetMainnetCopy && a.localnetCopy.restarted.Load() {
		resp.LocalnetNotice = "copy_restarted"
	}
	views := make(map[ServiceName]ServiceView, len(AllServices))
	for _, s := range AllServices {
		v := a.serviceView(s, in)
		if s == ServiceDetector && in.det.Mode == store.ModeOwn && in.det.SecretRef != "" {
			v.State, v.Message = ownDetectorState(a.checkDetector(ctx, in.det))
		}
		if s == ServiceTor && v.Mode == store.ModeOwn && egress.ProbeTorSOCKS(ctx, v.OwnAddr) != nil {
			v.State, v.Message = RowNotAnswering, "Your own Tor does not answer at this address. Requests that need Tor fail until it does."
		}
		views[s] = v
		resp.Services = append(resp.Services, v)
	}
	resp.Rows = a.statusRows(ctx, in, views)
	return resp, nil
}

func serviceMode(s ServiceName, in statusInputs) store.ServiceMode {
	switch s {
	case ServiceTor:
		return in.settings.TorMode
	case ServiceSim:
		return in.cfg.SimMode
	case ServiceHelios:
		return in.cfg.HeliosMode
	case ServiceDetector:
		return in.det.Mode
	case ServiceLocalnet:
		// The local test network is a network preset, not a mode: it runs
		// while its network is active.
		if in.localnetOn {
			return store.ModeIncluded
		}
	}
	return store.ModeOff
}

func (a *API) serviceView(s ServiceName, in statusInputs) ServiceView {
	v := ServiceView{Service: s, Mode: serviceMode(s, in)}
	switch v.Mode {
	case store.ModeOwn:
		v.State, v.Message = RowSetUp, ownServiceMessage(s)
		switch s {
		case ServiceTor:
			v.OwnAddr = ownTorAddr(in.settings)
		case ServiceSim:
			v.OwnAddr = in.cfg.SimAnvilURL
		case ServiceDetector:
			v.OwnAddr = "127.0.0.1:" + strconv.Itoa(in.det.Port)
			if in.det.SecretRef == "" {
				v.State, v.Message = RowNeedsSetup, "Pair your own privacy detector before Access Layer uses it."
			}
		}
		return v
	case store.ModeIncluded:
	default:
		v.State, v.Message = RowStopped, offServiceMessage(s)
		return v
	}
	if in.hostErr != nil {
		v.State = RowStopped
		switch {
		case errors.Is(in.hostErr, ErrHelperHostUnverified):
			v.Message = "Access Layer found a background helper that it does not trust, so it did not use it."
		case errors.Is(in.hostErr, ErrNoHelperHost):
			v.Message = "This copy of Access Layer has no background helper."
		case errors.Is(in.hostErr, errHelperHostStarting):
			v.State, v.Message = RowStarting, "Access Layer is starting its background helper."
		default:
			v.Message = "Access Layer could not start its background helper."
			v.CanRestart = true
		}
		return v
	}
	if s == ServiceHelios {
		v.State, v.Message, v.CanRestart = a.heliosRowState(in.cfg, in.chain, in.snap)
		v.Progress = in.snap.Services[s].Progress
		return v
	}
	st, ok := in.snap.Services[s]
	if !ok {
		// The host runs nothing for s yet: the worker applies it soon.
		st = HostServiceStatus{Service: s, State: "off"}
	}
	v.State, v.Message, v.Progress = hostRowState(st.State), serviceMessage(s, st), st.Progress
	// A restart cannot free a port that another program holds; Reset moves it.
	v.CanRestart = st.State == "ready" || (st.State == "stopped" && st.Reason != "port_taken")
	if s == ServiceLocalnet && in.cfg.LocalnetMode == executionstore.LocalnetMainnetCopy && st.State == "ready" {
		if failure := a.localnetCopy.failure.Load(); failure != nil {
			v.State, v.Message = RowStopped, failure.Message
		} else if a.localnetCopyIsReady(in.snap) {
			v.Message = "The mainnet copy is ready on this Mac."
		} else {
			v.State, v.Message = RowStarting, "The mainnet copy is waiting for its archive endpoint."
		}
	}
	return v
}

func hostRowState(state string) RowState {
	switch state {
	case "ready":
		return RowReady
	case "starting", "off", "":
		return RowStarting
	case "missing":
		return RowNeedsSetup
	default:
		return RowStopped
	}
}

func serviceLabel(s ServiceName) string {
	switch s {
	case ServiceTor:
		return "Tor"
	case ServiceSim:
		return "The payment simulator"
	case ServiceLocalnet:
		return "The local test network"
	case ServiceHelios:
		return "Chain data verification"
	case ServiceDetector:
		return "Privacy protection"
	}
	return "This service"
}

// serviceMessage is the fixed sentence for a bundled service in host state
// st.State with reason st.Reason. It never contains a path, an address or a
// host code.
func serviceMessage(s ServiceName, st HostServiceStatus) string {
	name := serviceLabel(s)
	switch st.State {
	case "ready":
		switch s {
		case ServiceTor:
			return "Tor is running. Requests from this Mac go through Tor."
		case ServiceSim:
			return "The payment simulator is running. Payments are checked on this Mac before you sign."
		case ServiceHelios:
			return "Chain data is checked on this Mac."
		}
		return name + " is running."
	case "starting", "off", "":
		switch {
		case st.Reason == "behind":
			return name + " is catching up with the network."
		case s == ServiceTor:
			return "Tor is starting. Nothing leaves this Mac until it is ready."
		}
		return name + " is starting."
	case "missing":
		return name + " is not included in this copy of Access Layer."
	case "stopped":
		switch st.Reason {
		case "exited":
			return name + " stopped unexpectedly. Restart it to try again."
		case "restart_limit":
			return name + " stopped after three restarts. Restart it to try again."
		case "port_not_owned":
			return name + " stopped because another program answered on its port."
		case "open_listener":
			return name + " stopped because it opened a network port that it must not use."
		case "port_taken":
			return name + " cannot start because another program uses its port. Reset it to use a new port."
		case "bad_settings":
			return name + " did not start because its settings were refused."
		case "not_bundled":
			return name + " is not included in this copy of Access Layer."
		case "chain_mismatch":
			return name + " stopped because it reported a different network than the active one."
		case "start_failed":
			return name + " could not start. Restart it to try again."
		}
	}
	return name + " stopped. Restart it to try again."
}

func offServiceMessage(s ServiceName) string {
	switch s {
	case ServiceTor:
		return "Tor is off."
	case ServiceSim:
		return "Your network provider checks payments, so it sees each payment before you approve it."
	case ServiceHelios:
		return "Chain data is not verified on this Mac."
	}
	return serviceLabel(s) + " is off."
}

// ownDetectorState turns the live check of the user's own paired detector
// (checkDetector) into the state and sentence of its status row and service,
// so they say what the Privacy section says.
func ownDetectorState(state, message string) (RowState, string) {
	switch state {
	case "ready":
		return RowSetUp, ownServiceMessage(ServiceDetector)
	case "loading":
		return RowStarting, message
	case "untrusted", "mismatch":
		return RowNotTrusted, message
	case "error":
		// The pairing key cannot be read, and pairing again stores a new one.
		return RowNeedsSetup, message
	}
	return RowNotAnswering, message
}

func ownServiceMessage(s ServiceName) string {
	switch s {
	case ServiceTor:
		return "Your own Tor answers at this address. Requests go through it."
	case ServiceSim:
		return "Payments are checked on your own simulator. Access Layer does not check it."
	case ServiceHelios:
		return "Chain data is checked by your own light client on the active network."
	case ServiceDetector:
		return "Your own privacy detector is set up."
	}
	return serviceLabel(s) + " is set up."
}

func (a *API) statusRows(ctx context.Context, in statusInputs, views map[ServiceName]ServiceView) []StatusRow {
	rows := make([]StatusRow, 0, 5)

	assistant := StatusRow{Area: "assistant", Section: SectionAssistant, State: RowNeedsSetup, Message: "Add a model to start chatting."}
	if in.settings.DefaultModelID != "" {
		assistant.State, assistant.Message = RowSetUp, "A model is set up."
	}
	rows = append(rows, assistant)

	privacy := StatusRow{Area: "privacy", Section: SectionPrivacy, State: views[ServiceDetector].State, Message: views[ServiceDetector].Message}
	rows = append(rows, privacy)

	network := StatusRow{Area: "network", Section: SectionNetwork, State: RowNeedsSetup, Message: "Add a network to read balances and check payments."}
	switch tor := views[ServiceTor]; {
	case tor.Mode == store.ModeIncluded && tor.State != RowReady:
		// Until Tor is ready, nothing reaches the network.
		network.State, network.Message = tor.State, tor.Message
	case in.cfg.HeliosMode == store.ModeIncluded && in.chain == core.Sepolia:
		// Reads go through chain data verification, so its state is the network's.
		helios := views[ServiceHelios]
		network.State, network.Message = helios.State, helios.Message
		if helios.State == RowReady {
			network.Message = "Using " + core.Sepolia.Name() + ". Chain data is checked on this Mac."
		}
	case in.localnetOn && in.chain == core.Anvil:
		// The local test network is the active network, so its state is the network's.
		local := views[ServiceLocalnet]
		network.State, network.Message = local.State, local.Message
		if local.State == RowReady {
			network.Message = "Using the local test network on this Mac."
		}
	case in.settings.ActiveRPCID != "":
		network.State, network.Message = RowSetUp, "A network is set up."
		if p, err := a.store.GetRPCProfile(ctx, in.settings.ActiveRPCID); err == nil && p.ChainID.Validate() == nil {
			network.Message = "Using " + p.ChainID.Name() + "."
		}
	}
	rows = append(rows, network)

	wallet := StatusRow{Area: "wallet", Section: SectionWallet, State: RowNeedsSetup, Message: "No wallet is connected."}
	if ws, err := a.store.GetWalletState(ctx); err == nil && ws != nil {
		wallet.State, wallet.Message = RowSetUp, "A wallet is connected."
		if ws.Source == store.WalletSourceWatchOnly {
			wallet.Message = "A watch-only address is set. It cannot sign."
		}
	}
	rows = append(rows, wallet)

	// The payment checks switch lives in the Network section.
	checks := StatusRow{Area: "payment_checks", Section: SectionChecks}
	switch sim := views[ServiceSim]; sim.Mode {
	case store.ModeIncluded, store.ModeOwn:
		checks.State, checks.Message = sim.State, sim.Message
	default:
		if in.cfg.AllowRPCSimulationFallback {
			checks.State, checks.Message = RowSetUp, "Your network provider checks payments before you sign."
		} else {
			checks.State, checks.Message = RowStopped, "Payments are not checked, so your wallet will not open. Turn on payment checks."
		}
	}
	rows = append(rows, checks)
	return rows
}

// RestartService starts a bundled service again.
func (a *API) RestartService(ctx context.Context, req RestartServiceRequest) (GetStatusResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetStatusResponse{}, err
	}
	if !slices.Contains(AllServices, req.Service) {
		return GetStatusResponse{}, NewError("invalid_params", "unknown service")
	}
	var in statusInputs
	var err error
	if in.settings, err = a.store.GetSettings(ctx); err != nil {
		return GetStatusResponse{}, err
	}
	if in.cfg, err = a.executionStore.GetExecutionConfig(ctx); err != nil {
		return GetStatusResponse{}, err
	}
	if in.det, err = a.store.GetDetectorConfig(ctx); err != nil {
		return GetStatusResponse{}, err
	}
	active, hasActive := a.activeProfile(ctx, in.settings)
	in.localnetOn = a.localnetOn(in.cfg, active, hasActive)
	if serviceMode(req.Service, in) != store.ModeIncluded {
		return GetStatusResponse{}, NewError("invalid_params", "Only a service included with Access Layer can restart.")
	}
	if a.helperHost == nil {
		return GetStatusResponse{}, NewError("helper_unavailable", "This copy of Access Layer has no background helper.")
	}
	if req.Service == ServiceHelios {
		// A restart also retries a check that failed, at once.
		a.helios.clearBlock()
		if _, ok := a.helios.current(); !ok {
			// Helios is not running, so the worker opens its sessions and starts it.
			a.kickServices()
			return a.status(ctx)
		}
	}
	a.serviceMu.Lock()
	if req.Service == ServiceLocalnet && in.cfg.LocalnetMode == executionstore.LocalnetMainnetCopy {
		if err := a.saveLocalnetCopyLocked(ctx, a.serviceSnapshot(ctx)); err != nil {
			a.serviceMu.Unlock()
			return GetStatusResponse{}, err
		}
		a.closeLocalnetCopyLocked()
		a.clearLocalnetCopyFailureLocked()
	}
	err = a.helperHost.Restart(ctx, req.Service)
	// After the user's restart, the app may restart the service once more at the limit.
	delete(a.limitRestarted, req.Service)
	a.serviceMu.Unlock()
	if err != nil {
		return GetStatusResponse{}, NewError("restart_failed", serviceLabel(req.Service)+" could not restart. Try again in a moment.")
	}
	a.kickServices()
	return a.status(ctx)
}

// SetServiceMode saves who runs a service and applies it to the helper host
// before it returns. The local test network is a network preset and has no
// mode (design 3.3, 4.3).
func (a *API) SetServiceMode(ctx context.Context, req SetServiceModeRequest) (GetStatusResponse, error) {
	if err := a.requireStore(); err != nil {
		return GetStatusResponse{}, err
	}
	if !slices.Contains(AllServices, req.Service) || req.Service == ServiceLocalnet || !req.Mode.Valid() {
		return GetStatusResponse{}, NewError("invalid_params", "Choose Tor, the simulator, Helios or the detector, and a mode of included, own or off.")
	}
	if err := a.setServiceMode(ctx, req); err != nil {
		return GetStatusResponse{}, err
	}
	// Helios's sessions open or close on the worker, which reads the network.
	a.kickServices()
	// changeMu is free again here, so a slow status does not hold back another change.
	return a.status(ctx)
}

// setServiceMode is the change of SetServiceMode. It holds changeMu across the
// downgrade dialog and the save.
func (a *API) setServiceMode(ctx context.Context, req SetServiceModeRequest) error {
	addr := strings.TrimSpace(req.OwnAddr)
	a.changeMu.Lock()
	defer a.changeMu.Unlock()
	// Payments are always checked before signing. The simulator's Off is "My network
	// provider": the provider checks payments, so it needs the same dialog as the fallback.
	if req.Service == ServiceSim && req.Mode == store.ModeOff {
		cfg, err := a.executionStore.GetExecutionConfig(ctx)
		if err != nil {
			return err
		}
		if !cfg.AllowRPCSimulationFallback {
			if err := a.approveDowngrade(ctx, providerCheckTitle, providerCheckMessage); err != nil {
				return err
			}
		}
	}
	if req.Service == ServiceDetector && req.Mode == store.ModeOff {
		hosted, err := a.defaultModelHosted(ctx)
		if err != nil {
			return err
		}
		if hosted {
			return NewError("detector_required", "Hosted models always use privacy protection. Make a model on this Mac the default to turn it off.")
		}
	}
	if req.Service == ServiceTor {
		// A refused address asks nothing, so it is checked before the dialog.
		if req.Mode == store.ModeOwn {
			if err := checkOwnTorAddr(addr); err != nil {
				return err
			}
		}
		settings, err := a.store.GetSettings(ctx)
		if err != nil {
			return err
		}
		// The wallet browser through Tor needs the app's Tor (DA-83), so turning Tor off
		// turns that switch off as well, after the same one dialog.
		browserTor := false
		if req.Mode == store.ModeOff {
			if browserTor, err = a.store.WalletBrowserTor(ctx); err != nil {
				return err
			}
		}
		if title, message := torDowngrade(settings.TorMode, req.Mode); title != "" {
			if browserTor {
				message += " The wallet browser then opens without Tor too, so your wallet's servers also see your IP address."
			}
			if err := a.approveDowngrade(ctx, title, message); err != nil {
				return err
			}
		}
		if browserTor {
			if err := a.store.SetWalletBrowserTor(ctx, false); err != nil {
				return err
			}
		}
	}
	a.serviceMu.Lock()
	if req.Service == ServiceTor {
		if err := a.saveLocalnetCopyLocked(ctx, a.serviceSnapshot(ctx)); err != nil {
			a.serviceMu.Unlock()
			return err
		}
		a.closeLocalnetCopyLocked()
		a.clearLocalnetCopyFailureLocked()
	}
	err := a.saveServiceMode(ctx, req.Service, req.Mode, addr)
	if err == nil {
		// A failed apply shows in the status, and the worker tries again.
		_ = a.syncServicesLocked(ctx)
	}
	a.serviceMu.Unlock()
	return err
}

// defaultModelHosted reports whether the default model connection leaves this Mac.
func (a *API) defaultModelHosted(ctx context.Context) (bool, error) {
	st, err := a.store.GetSettings(ctx)
	if err != nil || st.DefaultModelID == "" {
		return false, err
	}
	mc, err := a.store.GetModelConnection(ctx, st.DefaultModelID)
	if err != nil {
		return false, err
	}
	return modelIsRemote(mc.ForwardsRemote, mc.SafeOrigin), nil
}

// ensureHostedDetector turns on the included privacy detector when the default model is
// hosted: name protection is always on for hosted models, not a choice. A detector the user
// runs stays as it is. A failure shows in the status, and hosted chats wait for protection.
func (a *API) ensureHostedDetector(ctx context.Context) { a.repairHostedDetector(ctx, true) }

// repairHostedDetector is ensureHostedDetector; with apply false it only saves the mode
// and leaves applying it to the service worker.
func (a *API) repairHostedDetector(ctx context.Context, apply bool) {
	if a.store == nil {
		return
	}
	if hosted, err := a.defaultModelHosted(ctx); err != nil || !hosted {
		return
	}
	a.changeMu.Lock()
	defer a.changeMu.Unlock()
	if det, err := a.store.GetDetectorConfig(ctx); err != nil || det.Mode != store.ModeOff {
		return
	}
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	if err := a.saveServiceMode(ctx, ServiceDetector, store.ModeIncluded, ""); err != nil {
		logCause("hosted privacy detector", err)
		return
	}
	if apply {
		_ = a.syncServicesLocked(ctx)
	}
}

// ensurePaymentCheck turns the payment simulator back to Included when it was saved as Off
// with no provider fallback, which would leave payments unchecked.
func (a *API) ensurePaymentCheck(ctx context.Context) { a.repairPaymentCheck(ctx, true) }

// repairPaymentCheck is ensurePaymentCheck; with apply false it only saves the mode and leaves
// applying it to the service worker, so startup does not wait on the helper host.
func (a *API) repairPaymentCheck(ctx context.Context, apply bool) {
	if a.executionStore == nil {
		return
	}
	a.changeMu.Lock()
	defer a.changeMu.Unlock()
	if cfg, err := a.executionStore.GetExecutionConfig(ctx); err != nil || cfg.SimMode != store.ModeOff || cfg.AllowRPCSimulationFallback {
		return
	}
	a.serviceMu.Lock()
	defer a.serviceMu.Unlock()
	if err := a.saveServiceMode(ctx, ServiceSim, store.ModeIncluded, ""); err != nil {
		logCause("payment simulator", err)
		return
	}
	if apply {
		_ = a.syncServicesLocked(ctx)
	}
}

// approveDowngrade asks the user in a native dialog before a change that lowers
// privacy (design 4.4). A declined dialog returns canceled, and the caller
// changes nothing.
func (a *API) approveDowngrade(ctx context.Context, title, message string) error {
	if err := a.requirePrompter(); err != nil {
		return err
	}
	ok, err := a.prompter.Confirm(ctx, ConfirmRequest{
		Title:        title,
		Message:      message,
		ConfirmLabel: "Change",
		CancelLabel:  "Cancel",
	})
	if err != nil {
		return NewError("prompt_failed", "native confirmation failed")
	}
	if !ok {
		return NewError("canceled", "Nothing changed.")
	}
	return nil
}

// torDowngrade is the dialog for a change of the Tor mode that lowers privacy,
// or "" for any other change.
func torDowngrade(from, to store.ServiceMode) (title, message string) {
	switch {
	case to == store.ModeOff && from != store.ModeOff:
		return "Turn off Tor?", "Requests from this Mac then go straight to each service the app uses, and each of them sees your IP address."
	case from == store.ModeIncluded && to == store.ModeOwn:
		return "Switch to your own Tor?", "Access Layer checks the Tor that comes with it, but it cannot check yours. A Tor that is not genuine can see and change everything the app sends."
	}
	return "", ""
}

func checkOwnTorAddr(addr string) error {
	if addr == "" || store.ValidateTorSOCKSAddr(addr) != nil {
		return NewError("invalid_params", "Enter your own Tor address as 127.0.0.1 or [::1] and a port.")
	}
	return nil
}

// saveServiceMode stores the mode. The caller holds serviceMu.
func (a *API) saveServiceMode(ctx context.Context, s ServiceName, mode store.ServiceMode, addr string) error {
	switch s {
	case ServiceTor:
		if mode != store.ModeOwn {
			addr = ""
		} else if err := checkOwnTorAddr(addr); err != nil {
			return err
		}
		if err := a.store.SetTorMode(ctx, mode, addr, a.clock().UnixMilli()); err != nil {
			return err
		}
		a.watchRT.recheckSocket() // move a live watcher socket onto the new route now
		a.stopRailgunEngine()     // drop any Railgun background proxy bound to the old Tor route
		return nil
	case ServiceSim, ServiceHelios:
		cfg, err := a.executionStore.GetExecutionConfig(ctx)
		if err != nil {
			return err
		}
		if s == ServiceHelios {
			cfg.HeliosMode = mode
		} else {
			cfg.SimMode = mode
			// The three choices exclude each other: only "RPC provider (remote)" (Off) lets the
			// provider check payments.
			cfg.AllowRPCSimulationFallback = mode == store.ModeOff
			if mode == store.ModeOwn {
				dest, err := egress.ValidateRPCURL(addr)
				if addr == "" || err != nil || dest.Class != egress.ClassLoopbackHTTP ||
					(dest.CanonicalURL != dest.SafeOrigin && dest.CanonicalURL != dest.SafeOrigin+"/") {
					return NewError("invalid_params", "Enter your own simulator as http://127.0.0.1 and a port.")
				}
				cfg.SimAnvilURL = dest.SafeOrigin
			}
		}
		if err := a.executionStore.SetExecutionConfig(ctx, cfg); err != nil {
			return NewError("invalid_params", "This setting was refused.")
		}
		return nil
	case ServiceDetector:
		det, err := a.store.GetDetectorConfig(ctx)
		if err != nil {
			return err
		}
		// A build with no helper host (the Linux shell) has no included detector. When the
		// user's own detector is paired, turning protection on keeps it instead of
		// choosing a detector that cannot run.
		if mode == store.ModeIncluded && a.helperHost == nil && det.SecretRef != "" {
			mode = store.ModeOwn
		}
		det.Mode = mode
		if mode == store.ModeOwn && addr != "" {
			host, portStr, _ := strings.Cut(addr, ":")
			port, perr := strconv.Atoi(portStr)
			if egress.ValidateLoopbackAddr(addr) != nil || host != "127.0.0.1" || perr != nil || port < 1024 {
				return NewError("invalid_params", "Enter your own detector as 127.0.0.1 and a port from 1024.")
			}
			det.Port = port
		}
		if err := a.store.SetDetectorConfig(ctx, det); err != nil {
			return err
		}
		a.resetOwnKey(false)
		return nil
	}
	return NewError("invalid_params", "unknown service")
}
