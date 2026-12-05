package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/store"
)

// sessionKeyHex is the API's detector session key, as the host receives it.
func sessionKeyHex(t *testing.T, a *API) string {
	t.Helper()
	if a.detectorKey == nil {
		t.Fatal("the API has no detector session key")
	}
	return *a.detectorKey
}

// startProtocolHelper serves the detector protocol on 127.0.0.1:0 with key and returns the
// helper and its port.
func startProtocolHelper(t *testing.T, key []byte) (*protocolHelper, int) {
	t.Helper()
	helper := &protocolHelper{key: key}
	srv := httptest.NewServer(helper)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return helper, port
}

func setDetector(t *testing.T, h *testHarness, cfg store.DetectorConfig) {
	t.Helper()
	if err := h.store.SetDetectorConfig(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

// testModel is a fake model server that counts chat requests from its activation on.
type testModel struct {
	*fakeLlama
	base int32
}

func okModel(t *testing.T) *testModel {
	t.Helper()
	return &testModel{fakeLlama: newFakeLlama(t, replyWith(`{"tool":"reply","args":{"text":"OK"}}`))}
}

// activateModel saves a streaming llama-server connection to the fake model. A connection
// marked as forwarding counts as hosted (design 9.2).
func activateModel(t *testing.T, h *testHarness, m *testModel, forwards bool) {
	t.Helper()
	stream := true
	h.api.jsonWire = true
	activateDraft(t, h, ModelDraftRequest{
		Preset: "llama-server", BaseURL: m.srv.URL + "/v1", ModelID: "qwen-test",
		StreamEnabled: &stream, SetDefault: true, ForwardsRemote: forwards,
	})
	m.base = m.tests.Load()
}

// chatRequests counts every chat request that reached the model after activation, streaming
// or not.
func chatRequests(m *testModel) int {
	return len(m.requests()) + int(m.tests.Load()-m.base)
}

// Hosted and forwarding chats need the detector in every mode. With no detector that can run,
// the chat is blocked before anything reaches the model.
func TestHostedChatAlwaysRequiresDetector(t *testing.T) {
	for _, mode := range []store.ServiceMode{store.ModeOff, store.ModeIncluded, store.ModeOwn} {
		t.Run(string(mode), func(t *testing.T) {
			h := newTestHarness(t)
			// No helper host and no pairing, so no mode has a detector to use.
			setDetector(t, h, store.DetectorConfig{Mode: mode, Port: closedLoopbackPort(t)})
			llama := okModel(t)
			activateModel(t, h, llama, true)
			conv := newConversation(t, h)
			_, err := h.api.SendChat(t.Context(), SendChatRequest{ConversationID: conv, Text: "Tell Alice hello", RequestID: "r1"})
			if apiCode(err) != "detector_unavailable" {
				t.Fatalf("hosted chat in mode %s: err=%v, want detector_unavailable", mode, err)
			}
			if n := chatRequests(llama); n != 0 {
				t.Fatalf("%d chat requests reached the hosted model without the detector", n)
			}
		})
	}
}

// Local chats need the detector only while the local chats switch is on.
func TestLocalChatsUseDetectorOnlyWhenSwitchOn(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	helper, port := startProtocolHelper(t, mustHex(t, sessionKeyHex(t, h.api)))
	host.setServices(HostServiceStatus{Service: ServiceDetector, State: "ready", Addr: "127.0.0.1:" + strconv.Itoa(port)})
	leaseHelperHost(t, h)
	llama := okModel(t)
	activateModel(t, h, llama, false)

	// Off: a local chat runs without any detector, in every mode.
	for _, mode := range []store.ServiceMode{store.ModeOff, store.ModeIncluded} {
		setDetector(t, h, store.DetectorConfig{Mode: mode, Port: 42873})
		sendAndWait(t, h, newConversation(t, h), "Tell Alice hello", "off-"+string(mode))
		reqs := llama.requests()
		if body := reqs[len(reqs)-1]; !strings.Contains(body, "Alice") {
			t.Fatalf("mode %s with the switch off: the local chat was masked: %s", mode, body)
		}
	}
	if len(helper.texts) != 0 {
		t.Fatalf("the detector received %d texts while the local chats switch was off", len(helper.texts))
	}

	// On, with the detector off: the local chat is blocked.
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOff, LocalChats: true, Port: 42873})
	before := chatRequests(llama)
	_, err := h.api.SendChat(t.Context(), SendChatRequest{ConversationID: newConversation(t, h), Text: "Tell Alice hello", RequestID: "on-off"})
	if apiCode(err) != "detector_unavailable" || chatRequests(llama) != before {
		t.Fatalf("local chat with the switch on and the detector off: err=%v, %d new model requests", err, chatRequests(llama)-before)
	}

	// On, with the bundled detector: the local chat is masked.
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeIncluded, LocalChats: true, Port: 42873})
	sendAndWait(t, h, newConversation(t, h), "Tell Alice hello", "on-included")
	reqs := llama.requests()
	if body := reqs[len(reqs)-1]; strings.Contains(body, "Alice") || !strings.Contains(body, "[PERSON_") {
		t.Fatalf("local chat with the switch on was not masked: %s", body)
	}
}

// The bundled detector is reached on the port from the host snapshot, not the saved port, and
// it must prove the session key that the app sent to the host.
func TestIncludedDetectorUsesSessionKeyAndSnapshotPort(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	key := sessionKeyHex(t, h.api)
	helper, port := startProtocolHelper(t, mustHex(t, key))
	host.setServices(HostServiceStatus{Service: ServiceDetector, State: "ready", Addr: "127.0.0.1:" + strconv.Itoa(port)})
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOff, Port: closedLoopbackPort(t)})
	if _, err := h.api.SetServiceMode(t.Context(), SetServiceModeRequest{Service: ServiceDetector, Mode: store.ModeIncluded}); err != nil {
		t.Fatal(err)
	}
	apply, ok := lastApply(host, ServiceDetector)
	if !ok || !apply.On || apply.DetectorKey == nil || *apply.DetectorKey != key ||
		apply != (ServiceApply{Service: ServiceDetector, On: true, DetectorKey: apply.DetectorKey}) {
		t.Fatalf("detector apply = %v (found %t); want on with the session key and nothing else", apply, ok)
	}

	llama := okModel(t)
	activateModel(t, h, llama, true)
	sendAndWait(t, h, newConversation(t, h), "Tell Alice hello", "r1")
	reqs := llama.requests()
	if len(reqs) == 0 {
		t.Fatal("the hosted chat sent nothing")
	}
	if body := reqs[len(reqs)-1]; strings.Contains(body, "Alice") || !strings.Contains(body, "[PERSON_") {
		t.Fatalf("the bundled detector did not mask the hosted chat: %s", body)
	}
	if len(helper.texts) == 0 {
		t.Fatal("the bundled detector received no text")
	}
}

// A process on the snapshot port that cannot prove the session key receives no text.
func TestAppRefusesDetectorWithoutSessionKey(t *testing.T) {
	h := newTestHarness(t)
	host, _ := withFakeHelperHost(t, h)
	helper, port := startProtocolHelper(t, bytes.Repeat([]byte{7}, 32))
	host.setServices(HostServiceStatus{Service: ServiceDetector, State: "ready", Addr: "127.0.0.1:" + strconv.Itoa(port)})
	leaseHelperHost(t, h)
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeIncluded, Port: 42873})
	llama := okModel(t)
	activateModel(t, h, llama, true)
	_, err := h.api.SendChat(t.Context(), SendChatRequest{ConversationID: newConversation(t, h), Text: "Tell Alice hello", RequestID: "r1"})
	if apiCode(err) != "detector_untrusted" {
		t.Fatalf("SendChat with a detector that lacks the session key: err=%v, want detector_untrusted", err)
	}
	if len(helper.texts) != 0 {
		t.Fatalf("a detector without the session key received %d texts", len(helper.texts))
	}
	if n := chatRequests(llama); n != 0 {
		t.Fatalf("%d chat requests reached the model", n)
	}
}

// While the worker opens the host, or the host starts the bundled detector, the chat says it
// is starting. With no host, a host that cannot be reached, or a detector that stopped, it
// says it is not running.
func TestIncludedDetectorFollowsHostState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		services  []HostServiceStatus
		noHost    bool
		hostDown  bool
		notOpened bool
		wantCode  string
	}{
		{name: "helper not opened yet", notOpened: true, wantCode: "detector_loading"},
		{name: "starting", services: []HostServiceStatus{{Service: ServiceDetector, State: "starting"}}, wantCode: "detector_loading"},
		{name: "not applied yet", wantCode: "detector_loading"},
		{name: "stopped", services: []HostServiceStatus{{Service: ServiceDetector, State: "stopped", Reason: "exited"}}, wantCode: "detector_unavailable"},
		{name: "missing", services: []HostServiceStatus{{Service: ServiceDetector, State: "missing"}}, wantCode: "detector_unavailable"},
		{name: "ready on a port that is not loopback", services: []HostServiceStatus{{Service: ServiceDetector, State: "ready", Addr: "192.0.2.1:50000"}}, wantCode: "detector_unavailable"},
		{name: "no helper host", noHost: true, wantCode: "detector_unavailable"},
		{name: "host not running", hostDown: true, wantCode: "detector_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarness(t)
			if !tc.noHost {
				host, port := withFakeHelperHost(t, h)
				host.setServices(tc.services...)
				if tc.hostDown {
					port.connectErr = func(int) error { return ErrHelperHostNotRunning }
				}
				// The worker opens the host. A chat never does.
				if !tc.notOpened {
					if _, err := h.api.helperHost.Snapshot(t.Context()); (err != nil) != tc.hostDown {
						t.Fatalf("the worker's open: %v", err)
					}
				}
			}
			setDetector(t, h, store.DetectorConfig{Mode: store.ModeIncluded, Port: 42873})
			llama := okModel(t)
			activateModel(t, h, llama, true)
			_, err := h.api.SendChat(t.Context(), SendChatRequest{ConversationID: newConversation(t, h), Text: "Tell Alice hello", RequestID: "r1"})
			if apiCode(err) != tc.wantCode {
				t.Fatalf("SendChat: err=%v, want %s", err, tc.wantCode)
			}
			if n := chatRequests(llama); n != 0 {
				t.Fatalf("%d chat requests reached the model", n)
			}
		})
	}
}

var lowerHex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func TestSessionKeyIsFreshPerAPI(t *testing.T) {
	seen := map[string]bool{}
	for range 3 {
		a := New(Dependencies{})
		key := sessionKeyHex(t, a)
		if !lowerHex64.MatchString(key) {
			t.Fatalf("session key is not 64 lowercase hex digits (length %d)", len(key))
		}
		if seen[key] {
			t.Fatal("two APIs got the same session key")
		}
		seen[key] = true
	}
}

// Formatting an apply, or anything that holds one, never prints the key, with any verb and at
// any depth. Only the JSON line to the host carries it.
func TestServiceApplyFormattingHidesDetectorKey(t *testing.T) {
	api := New(Dependencies{})
	key := sessionKeyHex(t, api)
	apply := ServiceApply{Service: ServiceDetector, On: true, DetectorKey: &key}
	// The relay tokens of a Helios apply are local permissions, and fmt hides them the same way.
	exec, beacon := strings.Repeat("e", 32), strings.Repeat("b", 32)
	helios := ServiceApply{Service: ServiceHelios, On: true, ExecToken: &exec, BeaconToken: &beacon}
	type holder struct {
		inner ServiceApply
		plans map[ServiceName]ServiceApply
	}
	values := []any{
		apply, &apply, []ServiceApply{apply}, map[ServiceName]ServiceApply{ServiceDetector: apply},
		holder{inner: apply, plans: map[ServiceName]ServiceApply{ServiceDetector: apply}},
		hostRequest{Op: "apply", Apply: &apply}, apply.DetectorKey,
		helios, &helios, map[ServiceName]ServiceApply{ServiceHelios: helios}, hostRequest{Op: "apply", Apply: &helios},
		// The API holds the session key for the whole run.
		api,
	}
	for _, v := range values {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T", "%p"} {
			out := fmt.Sprintf(verb, v)
			for _, secret := range []string{key, exec, beacon} {
				if strings.Contains(out, secret) || strings.Contains(out, strings.ToUpper(secret)) ||
					strings.Contains(out, hex.EncodeToString([]byte(secret))) {
					t.Errorf("fmt.Sprintf(%q, %T) prints a secret", verb, v)
				}
			}
		}
	}
	if raw, err := json.Marshal(helios); err != nil || !strings.Contains(string(raw), `"execToken":"`+exec+`","beaconToken":"`+beacon+`"`) {
		t.Fatalf("the JSON apply does not carry the relay tokens: %s %v", raw, err)
	}
	raw, err := json.Marshal(apply)
	if err != nil || !strings.Contains(string(raw), `"detectorKey":"`+key+`"`) {
		t.Fatalf("the JSON apply does not carry the key: %v", err)
	}
	if raw, _ := json.Marshal(ServiceApply{Service: ServiceDetector}); strings.Contains(string(raw), "detectorKey") {
		t.Fatalf("an apply with no key still names the field: %s", raw)
	}
}

// Mode own reaches the user's detector on the saved port with the Keychain key, never the
// session key, and needs no helper host.
func TestOwnModeUsesKeychainKey(t *testing.T) {
	h := newTestHarness(t)
	ref := "0000000000000000000000000000000f"
	pairing := bytes.Repeat([]byte{9}, 32)
	if err := h.secrets.Put(t.Context(), ref, secretOf(hex.EncodeToString(pairing))); err != nil {
		t.Fatal(err)
	}
	helper, port := startProtocolHelper(t, pairing)
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOwn, Port: port, SecretRef: ref})
	llama := okModel(t)
	activateModel(t, h, llama, true)
	sendAndWait(t, h, newConversation(t, h), "Tell Alice hello", "r1")
	reqs := llama.requests()
	if body := reqs[len(reqs)-1]; strings.Contains(body, "Alice") || !strings.Contains(body, "[PERSON_") {
		t.Fatalf("the own detector did not mask the hosted chat: %s", body)
	}
	if len(helper.texts) == 0 {
		t.Fatal("the own detector received no text")
	}

	// A detector that holds only the session key is refused in mode own. A new text, because
	// the span cache answers a text that was already checked without asking any detector.
	sessionHelper, sessionPort := startProtocolHelper(t, mustHex(t, sessionKeyHex(t, h.api)))
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOwn, Port: sessionPort, SecretRef: ref})
	before := chatRequests(llama)
	_, err := h.api.SendChat(t.Context(), SendChatRequest{ConversationID: newConversation(t, h), Text: "Tell Alice goodbye", RequestID: "r2"})
	if apiCode(err) != "detector_untrusted" || len(sessionHelper.texts) != 0 || chatRequests(llama) != before {
		t.Fatalf("mode own with a detector keyed by the session key: err=%v, %d texts sent", err, len(sessionHelper.texts))
	}
}

// The local chats switch keeps the mode, the port and the pairing.
func TestSetDetectorLocalChats(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	ref := "0000000000000000000000000000000d"
	base := store.DetectorConfig{Mode: store.ModeOwn, Port: 43000, SecretRef: ref, PairedAtMs: 5}
	setDetector(t, h, base)
	for _, on := range []bool{true, false} {
		resp, err := h.api.SetDetectorLocalChats(ctx, SetDetectorLocalChatsRequest{LocalChats: on})
		if err != nil || len(resp.Rows) == 0 {
			t.Fatalf("SetDetectorLocalChats(%t) = %+v, %v", on, resp, err)
		}
		want := base
		want.LocalChats = on
		if cfg, err := h.store.GetDetectorConfig(ctx); err != nil || cfg != want {
			t.Fatalf("detector after SetDetectorLocalChats(%t) = %+v %v, want %+v", on, cfg, err, want)
		}
	}

	// The switch does not depend on the mode or a pairing (design 4.5).
	for _, cfg := range []store.DetectorConfig{{Mode: store.ModeIncluded, Port: 42873}, {Mode: store.ModeOwn, Port: 42873}} {
		setDetector(t, h, cfg)
		if _, err := h.api.SetDetectorLocalChats(ctx, SetDetectorLocalChatsRequest{LocalChats: true}); err != nil {
			t.Fatalf("SetDetectorLocalChats in mode %s with no pairing: %v", cfg.Mode, err)
		}
		if got, _ := h.store.GetDetectorConfig(ctx); !got.LocalChats || got.Mode != cfg.Mode {
			t.Fatalf("detector after SetDetectorLocalChats in mode %s = %+v", cfg.Mode, got)
		}
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A build with no helper host (the Linux shell) has no included detector. Turning protection
// on keeps a paired detector of the user's own instead of choosing one that cannot run.
func TestTurningOnKeepsAPairedOwnDetectorWithoutAHelperHost(t *testing.T) {
	h := newTestHarness(t)
	if h.api.helperHost != nil {
		t.Fatal("the test harness has a helper host")
	}
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOff, Port: 42999, SecretRef: "0123456789abcdef0123456789abcdef", PairedAtMs: 1})
	if _, err := h.api.SetServiceMode(t.Context(), SetServiceModeRequest{Service: ServiceDetector, Mode: store.ModeIncluded}); err != nil {
		t.Fatal(err)
	}
	det, err := h.store.GetDetectorConfig(t.Context())
	if err != nil || det.Mode != store.ModeOwn || det.Port != 42999 || det.SecretRef != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("detector = %+v %v; want the paired own detector kept", det, err)
	}

	// With nothing paired there is no own detector to keep, so the request stands.
	setDetector(t, h, store.DetectorConfig{Mode: store.ModeOff, Port: 42999})
	if _, err := h.api.SetServiceMode(t.Context(), SetServiceModeRequest{Service: ServiceDetector, Mode: store.ModeIncluded}); err != nil {
		t.Fatal(err)
	}
	if det, err := h.store.GetDetectorConfig(t.Context()); err != nil || det.Mode != store.ModeIncluded {
		t.Fatalf("unpaired detector = %+v %v; want included", det, err)
	}
}
