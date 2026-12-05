package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/detect"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
)

const pairingPrompt = "Paste the pairing token of your own detector."

// Pairing applies only to the user's own detector. In any other mode no prompt opens and
// nothing is stored.
func TestPairOnlyInOwnMode(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []store.ServiceMode{store.ModeOff, store.ModeIncluded} {
		t.Run(string(mode), func(t *testing.T) {
			h := newTestHarness(t)
			want := store.DetectorConfig{Mode: mode, LocalChats: true, Port: closedLoopbackPort(t)}
			setDetector(t, h, want)
			_, err := h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{})
			if apiCode(err) != "detector_not_own" {
				t.Fatalf("pairing in mode %s: err=%v, want detector_not_own", mode, err)
			}
			if n := len(h.prompter.secretReqs); n != 0 {
				t.Fatalf("pairing in mode %s opened %d prompts", mode, n)
			}
			if cfg, _ := h.store.GetDetectorConfig(ctx); cfg != want {
				t.Fatalf("detector after a refused pairing = %+v, want %+v", cfg, want)
			}
			if ids, _ := h.secrets.List(ctx); len(ids) != 0 {
				t.Fatalf("a refused pairing stored %d Keychain items", len(ids))
			}
		})
	}

	t.Run("own", func(t *testing.T) {
		h := newTestHarness(t)
		key := bytes.Repeat([]byte{3}, 32)
		_, port := startProtocolHelper(t, key)
		setDetector(t, h, store.DetectorConfig{Mode: store.ModeOwn, Port: port})
		h.prompter.secretBytes = []byte(hex.EncodeToString(key))
		view, err := h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{})
		if err != nil || view.State != "ready" || !view.Paired || view.Mode != store.ModeOwn || view.Port != port {
			t.Fatalf("pairing in mode own = %+v, %v", view, err)
		}
		if got := h.prompter.secretReqs[0].Message; !strings.HasPrefix(got, pairingPrompt) {
			t.Fatalf("pairing prompt = %q, want it to start with %q", got, pairingPrompt)
		}
		// The user reads the prompt, so it names no path (design 3.4). docs/setup.md has it.
		requirePlainMessage(t, "pairing prompt", h.prompter.secretReqs[0].Message)
		if strings.Contains(h.prompter.secretReqs[0].Message, "~") {
			t.Fatalf("pairing prompt %q names a home path", h.prompter.secretReqs[0].Message)
		}
	})
}

// setLocalChats reads the row again under serviceMu after its dialog, so a pairing saved while
// the dialog was open stays.
func TestLocalChatsDialogKeepsAPairingSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	key := bytes.Repeat([]byte{3}, 32)
	_, port := startProtocolHelper(t, key)
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOwn, LocalChats: true, Port: port})
	h.prompter.secretBytes = []byte(hex.EncodeToString(key))
	var pairErr error
	h.prompter.onConfirm = func(ConfirmRequest) {
		_, pairErr = h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{})
	}
	if _, err := h.api.SetDetectorLocalChats(ctx, SetDetectorLocalChatsRequest{LocalChats: false}); err != nil {
		t.Fatal(err)
	}
	if pairErr != nil {
		t.Fatalf("pairing while the dialog was open: %v", pairErr)
	}
	cfg, err := h.store.GetDetectorConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SecretRef == "" || cfg.Mode != store.ModeOwn || cfg.LocalChats {
		t.Fatalf("detector after the dialog = %+v; want the pairing kept and local chats off", cfg)
	}
}

func TestPairCancelReturnsCanceled(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	want := store.DetectorConfig{Mode: store.ModeOwn, Port: closedLoopbackPort(t)}
	setDetector(t, h, want)
	h.prompter.secretOK = false
	if _, err := h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{}); apiCode(err) != "canceled" {
		t.Fatalf("canceled pairing: err=%v, want canceled", err)
	}
	if cfg, _ := h.store.GetDetectorConfig(ctx); cfg != want {
		t.Fatalf("detector after a canceled pairing = %+v, want %+v", cfg, want)
	}
}

func TestAddContactCancelReturnsCanceled(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	h.prompter.confirmAllow = false
	addr := core.Address{0x5e, 0x11}
	if _, err := h.api.AddContact(ctx, AddContactRequest{Label: "Bob", Address: addr.Checksum()}); apiCode(err) != "canceled" {
		t.Fatalf("canceled contact: err=%v, want canceled", err)
	}
	if cs, _ := h.store.ListContacts(ctx); len(cs) != 0 {
		t.Fatalf("a canceled contact was saved: %+v", cs)
	}
}

// requirePlainMessage fails unless msg is a sentence that names no script, path or option.
func requirePlainMessage(t *testing.T, what, msg string) {
	t.Helper()
	for _, bad := range []string{"scripts/", "/", "--"} {
		if strings.Contains(msg, bad) {
			t.Errorf("%s message %q contains %q", what, msg, bad)
		}
	}
	runes := []rune(msg)
	if len(runes) == 0 || !unicode.IsUpper(runes[0]) || !strings.HasSuffix(msg, ".") || !strings.Contains(msg, " ") {
		t.Errorf("%s message %q is not a sentence", what, msg)
	}
}

func TestDetectorMessagesNameNoScriptOrPath(t *testing.T) {
	for _, tc := range []struct {
		err        error
		code, lead string
	}{
		{thread.ErrDetectorUnavailable, "detector_unavailable", "Privacy protection is not running"},
		{thread.ErrDetectorFailed, "detector_failed", "Privacy protection is not running"},
		{detect.ErrUnreachable, "detector_failed", "Privacy protection is not running"},
		{detect.ErrResponse, "detector_failed", "Privacy protection is not running"},
		{detect.ErrNotReady, "detector_loading", "Privacy protection is starting"},
		{detect.ErrAuth, "detector_untrusted", ""},
		{detect.ErrPolicyMismatch, "detector_untrusted", ""},
	} {
		apiErr, ok := mapDetectorError(tc.err)
		if !ok || apiErr.Code != tc.code {
			t.Fatalf("mapDetectorError(%v) = %+v %t, want code %s", tc.err, apiErr, ok, tc.code)
		}
		requirePlainMessage(t, tc.code, apiErr.Message)
		if !strings.HasPrefix(apiErr.Message, tc.lead) {
			t.Errorf("%s message %q does not start with %q", tc.code, apiErr.Message, tc.lead)
		}
	}
	for _, v := range detectorViews(t) {
		requirePlainMessage(t, "view "+v.name, v.view.Message)
	}
}

// challengeHelper answers only the challenge, proving key, with a chosen ready flag and policy.
type challengeHelper struct {
	key    []byte
	ready  bool
	policy string
}

func (c challengeHelper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]string
	_ = json.Unmarshal(body, &req)
	if r.URL.Path != egress.DetectorChallengePath {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	server := strings.Repeat("cd", 16)
	model := detect.ModelID + "@" + detect.ModelRevision
	ready := strconv.FormatBool(c.ready)
	h := hmac.New(sha256.New, c.key)
	for _, p := range []string{"verity-detector/v1/helper", req["client_nonce"], server, model, c.policy, ready} {
		h.Write([]byte(p + "\n"))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"server_nonce": server, "ready": c.ready, "model": model, "policy": c.policy, "proof": hex.EncodeToString(h.Sum(nil))})
}

func startChallengeHelper(t *testing.T, c challengeHelper) int {
	t.Helper()
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	return port
}

type namedView struct {
	name      string
	cfg       store.DetectorConfig
	wantState string
	view      PrivacyDetectorView
}

// detectorViews builds the Settings view in every state that it can report.
func detectorViews(t *testing.T) []namedView {
	t.Helper()
	ctx := context.Background()
	pairing := bytes.Repeat([]byte{4}, 32)
	ref := "0000000000000000000000000000000c"
	other := bytes.Repeat([]byte{8}, 32)
	var out []namedView
	add := func(name string, h *testHarness, cfg store.DetectorConfig, wantState string) {
		setDetector(t, h, cfg)
		v, err := h.api.GetPrivacyDetector(ctx, GetPrivacyDetectorRequest{})
		if err != nil {
			t.Fatalf("GetPrivacyDetector (%s): %v", name, err)
		}
		out = append(out, namedView{name: name, cfg: cfg, wantState: wantState, view: v})
	}

	h := newTestHarness(t)
	if err := h.secrets.Put(ctx, ref, secretOf(hex.EncodeToString(pairing))); err != nil {
		t.Fatal(err)
	}
	_, readyPort := startProtocolHelper(t, pairing)
	_, otherPort := startProtocolHelper(t, other)
	loadingPort := startChallengeHelper(t, challengeHelper{key: pairing, ready: false, policy: detect.PolicySHA256})
	mismatchPort := startChallengeHelper(t, challengeHelper{key: pairing, ready: true, policy: strings.Repeat("0", 64)})
	unused := closedLoopbackPort(t)
	add("off", h, store.DetectorConfig{Mode: store.ModeOff, Port: unused}, "off")
	add("own unpaired", h, store.DetectorConfig{Mode: store.ModeOwn, LocalChats: true, Port: unused}, "unpaired")
	add("own ready", h, store.DetectorConfig{Mode: store.ModeOwn, Port: readyPort, SecretRef: ref}, "ready")
	add("own loading", h, store.DetectorConfig{Mode: store.ModeOwn, Port: loadingPort, SecretRef: ref}, "loading")
	add("own untrusted", h, store.DetectorConfig{Mode: store.ModeOwn, Port: otherPort, SecretRef: ref}, "untrusted")
	add("own mismatch", h, store.DetectorConfig{Mode: store.ModeOwn, Port: mismatchPort, SecretRef: ref}, "mismatch")
	add("own unreachable", h, store.DetectorConfig{Mode: store.ModeOwn, Port: closedLoopbackPort(t), SecretRef: ref}, "unreachable")
	add("own key missing", h, store.DetectorConfig{Mode: store.ModeOwn, Port: readyPort, SecretRef: "0000000000000000000000000000000b"}, "error")
	add("included without a host", h, store.DetectorConfig{Mode: store.ModeIncluded, LocalChats: true, Port: unused}, "unreachable")

	hh := newTestHarness(t)
	host, _ := withFakeHelperHost(t, hh)
	leaseHelperHost(t, hh)
	session := mustHex(t, sessionKeyHex(t, hh.api))
	_, sessionPort := startProtocolHelper(t, session)
	_, wrongPort := startProtocolHelper(t, other)
	included := store.DetectorConfig{Mode: store.ModeIncluded, Port: closedLoopbackPort(t)}
	host.setServices(HostServiceStatus{Service: ServiceDetector, State: "starting"})
	add("included starting", hh, included, "loading")
	host.setServices(HostServiceStatus{Service: ServiceDetector, State: "stopped", Reason: "exited"})
	add("included stopped", hh, included, "unreachable")
	host.setServices(HostServiceStatus{Service: ServiceDetector, State: "ready", Addr: "127.0.0.1:" + strconv.Itoa(sessionPort)})
	add("included ready", hh, included, "ready")
	host.setServices(HostServiceStatus{Service: ServiceDetector, State: "ready", Addr: "127.0.0.1:" + strconv.Itoa(wrongPort)})
	add("included untrusted", hh, included, "untrusted")
	return out
}

func TestDetectorViewHasNoRawStates(t *testing.T) {
	raw := map[string]bool{}
	for _, s := range []string{"unpaired", "off", "ready", "loading", "untrusted", "mismatch", "unreachable", "error", "starting", "stopped", "missing"} {
		raw[s] = true
	}
	for _, v := range detectorViews(t) {
		if v.view.State != v.wantState {
			t.Errorf("%s: state %q, want %q", v.name, v.view.State, v.wantState)
		}
		if raw[strings.ToLower(strings.TrimSuffix(v.view.Message, "."))] {
			t.Errorf("%s: message %q is a raw state word", v.name, v.view.Message)
		}
		requirePlainMessage(t, v.name, v.view.Message)
		// Privacy shows this sentence, and it has no Check button.
		if strings.Contains(v.view.Message, "check again") {
			t.Errorf("%s: message %q asks for a check that the page does not offer", v.name, v.view.Message)
		}
		if v.view.Mode != v.cfg.Mode || v.view.LocalChats != v.cfg.LocalChats || v.view.Enabled != v.cfg.LocalChats {
			t.Errorf("%s: view mode %q, local chats %t, enabled %t; config %+v", v.name, v.view.Mode, v.view.LocalChats, v.view.Enabled, v.cfg)
		}
	}
}

// switchingPrompter answers the pairing prompt after it moves the detector out of mode own,
// as a Settings change while the native prompt is open would.
type switchingPrompter struct {
	Prompter
	h     *testHarness
	token []byte
}

func (p switchingPrompter) ReadSecret(ctx context.Context, _ SecretPromptRequest) ([]byte, bool, error) {
	if err := p.h.store.SetDetectorConfig(ctx, store.DetectorConfig{Mode: store.ModeIncluded, Port: 42000}); err != nil {
		return nil, false, err
	}
	return bytes.Clone(p.token), true, nil
}

func TestPairRefusedWhenModeLeavesOwnDuringPrompt(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	key := bytes.Repeat([]byte{6}, 32)
	_, port := startProtocolHelper(t, key)
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOwn, Port: port})
	h.api.prompter = switchingPrompter{Prompter: h.prompter, h: h, token: []byte(hex.EncodeToString(key))}
	if _, err := h.api.PairPrivacyDetector(ctx, PairPrivacyDetectorRequest{}); apiCode(err) != "detector_not_own" {
		t.Fatalf("pairing after the mode left own: err=%v, want detector_not_own", err)
	}
	if cfg, _ := h.store.GetDetectorConfig(ctx); cfg != (store.DetectorConfig{Mode: store.ModeIncluded, Port: 42000}) {
		t.Fatalf("pairing overwrote the new mode: %+v", cfg)
	}
	if ids, _ := h.secrets.List(ctx); len(ids) != 0 {
		t.Fatalf("a refused pairing left %d Keychain items", len(ids))
	}
}
