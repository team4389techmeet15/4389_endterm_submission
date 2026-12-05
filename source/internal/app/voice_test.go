package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type fakeVoice struct {
	engines  []VoiceEngineInfo
	started  []string
	stopped  int
	canceled int
	startErr error
}

func (f *fakeVoice) SetVoiceEventSink(func(VoiceEvent)) {}
func (f *fakeVoice) VoiceEngines() []VoiceEngineInfo    { return f.engines }
func (f *fakeVoice) StartVoice(_ context.Context, engine string) error {
	if f.startErr != nil {
		return f.startErr
	}
	f.started = append(f.started, engine)
	return nil
}
func (f *fakeVoice) StopVoice(context.Context) error   { f.stopped++; return nil }
func (f *fakeVoice) CancelVoice(context.Context) error { f.canceled++; return nil }

func TestVoiceUnavailableWithoutPort(t *testing.T) {
	api := New(Dependencies{})
	st, err := api.GetVoiceStatus(context.Background(), VoiceStatusRequest{})
	if err != nil || len(st.Engines) != 0 {
		t.Fatalf("GetVoiceStatus = %+v, %v; want no engines and no error", st, err)
	}
	if _, err := api.StartVoice(context.Background(), StartVoiceRequest{Engine: VoiceEngineAppleUS}); err == nil {
		t.Fatal("StartVoice without a voice port succeeded")
	}
}

func TestVoiceStatusDropsUnknownEngines(t *testing.T) {
	fv := &fakeVoice{engines: []VoiceEngineInfo{
		{ID: VoiceEngineAppleUS, Available: true, Live: true},
		{ID: "cloud-engine", Available: true},
	}}
	api := New(Dependencies{Voice: fv})
	st, err := api.GetVoiceStatus(context.Background(), VoiceStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Engines) != 1 || st.Engines[0].ID != VoiceEngineAppleUS {
		t.Fatalf("engines = %+v, want only %s", st.Engines, VoiceEngineAppleUS)
	}
}

func TestStartVoiceRefusesUnknownEngine(t *testing.T) {
	fv := &fakeVoice{}
	api := New(Dependencies{Voice: fv})
	if _, err := api.StartVoice(context.Background(), StartVoiceRequest{Engine: "cloud-engine"}); err == nil {
		t.Fatal("unknown engine accepted")
	}
	if len(fv.started) != 0 {
		t.Fatalf("port started for an unknown engine: %v", fv.started)
	}
	if _, err := api.StartVoice(context.Background(), StartVoiceRequest{Engine: VoiceEngineAppleNew}); err != nil {
		t.Fatalf("StartVoice(%s) = %v", VoiceEngineAppleNew, err)
	}
	if _, err := api.StopVoice(context.Background(), VoiceControlRequest{}); err != nil || fv.stopped != 1 {
		t.Fatalf("StopVoice = %v, stopped = %d", err, fv.stopped)
	}
	if _, err := api.CancelVoice(context.Background(), VoiceControlRequest{}); err != nil || fv.canceled != 1 {
		t.Fatalf("CancelVoice = %v, canceled = %d", err, fv.canceled)
	}
}

func TestStartVoiceReportsPortError(t *testing.T) {
	api := New(Dependencies{Voice: &fakeVoice{startErr: errors.New("microphone access denied")}})
	_, err := api.StartVoice(context.Background(), StartVoiceRequest{Engine: VoiceEngineAppleUS})
	if err == nil || !strings.Contains(err.Error(), "microphone access denied") {
		t.Fatalf("err = %v, want the port's message", err)
	}
}

func TestParseVoiceEvent(t *testing.T) {
	cases := map[string]struct {
		raw  string
		want bool
	}{
		"partial":        {`{"type":"partial","engine":"apple-en-US","session":1,"text":"send 18 USDC"}`, true},
		"final new api":  {`{"type":"final","engine":"apple-new-en-US","session":2,"text":" send 18 USDC ","elapsedMs":410}`, true},
		"state":          {`{"type":"state","engine":"apple-en-IN","session":3,"state":"listening"}`, true},
		"unknown type":   {`{"type":"eval","engine":"apple-en-US","session":1}`, false},
		"unknown engine": {`{"type":"final","engine":"cloud","session":1,"text":"x"}`, false},
		"unknown state":  {`{"type":"state","engine":"apple-en-US","session":1,"state":"recording"}`, false},
		"not json":       {`send 18 USDC`, false},
		"oversized text": {`{"type":"final","engine":"apple-en-US","session":1,"text":"` + strings.Repeat("a", maxVoiceTextBytes+1) + `"}`, false},
		// encoding/json replaces invalid UTF-8 with U+FFFD, so the event is safe to forward.
		"invalid utf8 replaced": {"{\"type\":\"final\",\"engine\":\"apple-en-US\",\"session\":1,\"text\":\"\xff\"}", true},
	}
	for name, tc := range cases {
		ev, ok := ParseVoiceEvent([]byte(tc.raw))
		if ok != tc.want {
			t.Errorf("%s: ok = %v, want %v (%+v)", name, ok, tc.want, ev)
		}
	}
	ev, _ := ParseVoiceEvent([]byte(`{"type":"final","engine":"apple-new-en-US","session":2,"text":" send 18 USDC "}`))
	if ev.Text != "send 18 USDC" {
		t.Errorf("text not trimmed: %q", ev.Text)
	}
}

func TestFixVoiceTokens(t *testing.T) {
	cases := []struct {
		in, want string
		changes  int
	}{
		// Mishearings seen in the speech tests.
		{"Swap 2F for Saint death on Lido", "Swap 2 ETH for Saint death on Lido", 1},
		{"Stake 30 ADH with Lido", "Stake 30 ETH with Lido", 1},
		{"Send 1 8th to my wallet.", "Send 1 ETH to my wallet.", 1},
		{"Deposit 15 die into Aave", "Deposit 15 DAI into Aave", 1},
		{"Pay 13 dye for lunch and 2 EDH to Bob", "Pay 13 DAI for lunch and 2 ETH to Bob", 2},
		// Left alone: a hex address read aloud, dates, numbers with no token, correct text.
		{"for 0X 137F 27029 that is the side desk", "for 0X 137F 27029 that is the side desk", 0},
		{"Pay rent on the 28th of May", "Pay rent on the 28th of May", 0},
		{"Send 1.58 to my wallet", "Send 1.58 to my wallet", 0},
		{"Send 2 ETH to Bob", "Send 2 ETH to Bob", 0},
		{"Send two ether to Bob", "Send two ether to Bob", 0},
	}
	for _, tc := range cases {
		got, changes := FixVoiceTokens(tc.in)
		if got != tc.want || len(changes) != tc.changes {
			t.Errorf("FixVoiceTokens(%q) = %q, %v; want %q with %d changes", tc.in, got, changes, tc.want, tc.changes)
		}
	}
}

func TestParseVoiceEventFixesOnlyFinal(t *testing.T) {
	partial, _ := ParseVoiceEvent([]byte(`{"type":"partial","engine":"apple-en-US","session":1,"text":"Stake 30 ADH with Lido"}`))
	if partial.Text != "Stake 30 ADH with Lido" || partial.Changes != nil {
		t.Errorf("partial changed: %+v", partial)
	}
	final, _ := ParseVoiceEvent([]byte(`{"type":"final","engine":"apple-en-US","session":1,"text":"Stake 30 ADH with Lido","changes":[{"from":"x","to":"y"}]}`))
	if final.Text != "Stake 30 ETH with Lido" || len(final.Changes) != 1 || final.Changes[0].From != "ADH" {
		t.Errorf("final = %+v, want ETH fix reported once and native changes dropped", final)
	}
}

type recordNotifier struct{ notices []Notice }

func (r *recordNotifier) Notify(n Notice) { r.notices = append(r.notices, n) }

func TestSpokenAmountsComeFromRecordedTranscripts(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	notes := &recordNotifier{}
	api := New(Dependencies{Voice: &fakeVoice{}, Notifier: notes, Clock: func() time.Time { return now }})
	api.handleVoiceEvent(VoiceEvent{Type: "partial", Engine: VoiceEngineAppleNew, Text: "send 15"})
	api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleNew, Text: "Send 15 USDC to bob and 2 ETH to carol"})
	if len(notes.notices) != 2 || notes.notices[1].Kind != "voice.event" {
		t.Fatalf("events not forwarded: %+v", notes.notices)
	}

	// Unrelated text uses no transcript and keeps it for later.
	if got := api.spokenAmountsFor("What is my balance on 2 chains?"); len(got) != 0 {
		t.Fatalf("unrelated message marked spoken: %v", got)
	}
	// The user corrected 15 to 50 by hand: only 2 stays spoken.
	got := api.spokenAmountsFor("Send 50 USDC to bob and 2 ETH to carol")
	if len(got) != 1 || got[0] != "2" {
		t.Fatalf("spoken = %v, want [2]", got)
	}
	// A transcript marks one message only.
	if got := api.spokenAmountsFor("Send 50 USDC to bob and 2 ETH to carol"); len(got) != 0 {
		t.Fatalf("transcript reused: %v", got)
	}
}

func TestSpokenTranscriptsExpire(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	api := New(Dependencies{Voice: &fakeVoice{}, Clock: func() time.Time { return now }})
	api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleUS, Text: "Pay 1,200 USDC to the shop"})
	now = now.Add(voiceTranscriptTTL + time.Second)
	if got := api.spokenAmountsFor("Pay 1,200 USDC to the shop"); len(got) != 0 {
		t.Fatalf("expired transcript used: %v", got)
	}
	api.handleVoiceEvent(VoiceEvent{Type: "final", Engine: VoiceEngineAppleUS, Text: "Pay 1,200 USDC to the shop"})
	if got := api.spokenAmountsFor("Pay 1,200 USDC to the shop"); len(got) != 1 || got[0] != "1200" {
		t.Fatalf("spoken = %v, want [1200]", got)
	}
}
