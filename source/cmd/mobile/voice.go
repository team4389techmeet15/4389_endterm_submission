package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"accesslayer/internal/app"
)

type voiceNative interface{ voiceCommand(uint64, []byte) }
type voiceReply struct {
	Engines []app.VoiceEngineInfo `json:"engines"`
	Error   string                `json:"error"`
}
type mobileVoice struct {
	host     voiceNative
	lifetime context.Context
	next     uint64
	mu       sync.Mutex
	pending  map[uint64]chan voiceReply
	sink     func(app.VoiceEvent)
}

// command waits for the shell's response without blocking its main thread.
func (v *mobileVoice) command(ctx context.Context, action, engine string) (voiceReply, error) {
	if err := ctx.Err(); err != nil {
		return voiceReply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ch := make(chan voiceReply, 1)
	v.mu.Lock()
	v.next++
	id := v.next
	v.pending[id] = ch
	v.mu.Unlock()
	defer func() { v.mu.Lock(); delete(v.pending, id); v.mu.Unlock() }()
	raw, _ := json.Marshal(map[string]string{"action": action, "engine": engine})
	v.host.voiceCommand(id, raw)
	select {
	case reply := <-ch:
		if reply.Error != "" {
			return reply, errors.New(reply.Error)
		}
		return reply, nil
	case <-ctx.Done():
		return voiceReply{}, ctx.Err()
	case <-v.lifetime.Done():
		return voiceReply{}, v.lifetime.Err()
	}
}

func (v *mobileVoice) SetVoiceEventSink(sink func(app.VoiceEvent)) {
	v.mu.Lock()
	v.sink = sink
	v.mu.Unlock()
}
func (v *mobileVoice) VoiceEngines() []app.VoiceEngineInfo {
	reply, _ := v.command(v.lifetime, "status", "")
	return reply.Engines
}
func (v *mobileVoice) StartVoice(ctx context.Context, engine string) error {
	_, err := v.command(ctx, "start", engine)
	if err != nil {
		v.host.voiceCommand(0, []byte(`{"action":"cancel"}`))
	}
	return err
}
func (v *mobileVoice) StopVoice(ctx context.Context) error {
	_, err := v.command(ctx, "stop", "")
	return err
}
func (v *mobileVoice) CancelVoice(ctx context.Context) error {
	_, err := v.command(ctx, "cancel", "")
	return err
}

// answer resolves only a command that is still waiting.
func (v *mobileVoice) answer(id uint64, raw []byte) {
	if len(raw) > 8192 {
		return
	}
	var reply voiceReply
	if json.Unmarshal(raw, &reply) != nil {
		return
	}
	v.mu.Lock()
	ch := v.pending[id]
	v.mu.Unlock()
	if ch != nil {
		select {
		case ch <- reply:
		default:
		}
	}
}

// event validates native transcripts before the core records spoken amounts.
func (v *mobileVoice) event(raw []byte) {
	if len(raw) > 32768 {
		return
	}
	event, ok := app.ParseVoiceEvent(raw)
	if !ok {
		return
	}
	v.mu.Lock()
	sink := v.sink
	v.mu.Unlock()
	if sink != nil {
		sink(event)
	}
}
