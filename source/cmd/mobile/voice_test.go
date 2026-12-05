package main

import (
	"context"
	"encoding/json"
	"testing"

	"accesslayer/internal/app"
)

type testVoiceHost struct{ command func(uint64, []byte) }

func (h testVoiceHost) voiceCommand(id uint64, raw []byte) { h.command(id, raw) }

func TestMobileVoiceCommandsAndValidatedTranscripts(t *testing.T) {
	voice := &mobileVoice{lifetime: context.Background(), pending: map[uint64]chan voiceReply{}}
	var actions []string
	voice.host = testVoiceHost{func(id uint64, raw []byte) {
		var request map[string]string
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, request["action"])
		voice.answer(id, []byte(`{"engines":[{"id":"apple-en-US","available":true}]}`))
	}}
	if len(voice.VoiceEngines()) != 1 {
		t.Fatal("missing shell engines")
	}
	if err := voice.StartVoice(context.Background(), app.VoiceEngineAppleUS); err != nil {
		t.Fatal(err)
	}
	if err := voice.StopVoice(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := voice.CancelVoice(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(actions) != 4 || actions[0] != "status" || actions[1] != "start" || actions[2] != "stop" || actions[3] != "cancel" {
		t.Fatal(actions)
	}
	var events []app.VoiceEvent
	voice.SetVoiceEventSink(func(event app.VoiceEvent) { events = append(events, event) })
	voice.event([]byte(`{"type":"final","engine":"apple-en-US","session":1,"text":"Send 2 ADH to Alice"}`))
	voice.event([]byte(`{"type":"final","engine":"untrusted","session":1,"text":"ignored"}`))
	if len(events) != 1 || events[0].Text != "Send 2 ETH to Alice" || len(events[0].Changes) != 1 {
		t.Fatalf("events: %+v", events)
	}
}

func TestMobileVoiceCommandCancellationCleansPendingReply(t *testing.T) {
	voice := &mobileVoice{lifetime: context.Background(), pending: map[uint64]chan voiceReply{}, host: testVoiceHost{func(uint64, []byte) {}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := voice.StartVoice(ctx, app.VoiceEngineAppleUS); err == nil {
		t.Fatal("canceled command succeeded")
	}
	if len(voice.pending) != 0 {
		t.Fatal("pending reply leaked")
	}
}
