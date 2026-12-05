//go:build darwin

package main

/*
#cgo darwin LDFLAGS: -framework AVFoundation -framework Speech
#include <stdlib.h>
#include "voice_darwin.h"
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"unsafe"

	"accesslayer/internal/app"
)

// darwinVoice implements app.VoiceInput over the native capture and recognition code in
// voice_darwin.m (DA-58). All audio stays on this Mac.
type darwinVoice struct{}

// voiceSink receives validated events. app.API sets it to record transcripts for the amount
// safeguard; without it, events go to the page directly.
var (
	voiceSinkMu sync.RWMutex
	voiceSink   func(app.VoiceEvent)
)

// Voice returns the native speech-to-text port. services.go picks it up by interface.
func (s *darwinShell) Voice() app.VoiceInput { return darwinVoice{} }

func (darwinVoice) SetVoiceEventSink(sink func(app.VoiceEvent)) {
	voiceSinkMu.Lock()
	voiceSink = sink
	voiceSinkMu.Unlock()
}

func (darwinVoice) VoiceEngines() []app.VoiceEngineInfo {
	var cJSON *C.char
	var cLen C.size_t
	if C.al_voice_engines_json(&cJSON, &cLen) == 0 {
		return nil
	}
	defer C.free(unsafe.Pointer(cJSON))
	var engines []app.VoiceEngineInfo
	if err := json.Unmarshal(C.GoBytes(unsafe.Pointer(cJSON), C.int(cLen)), &engines); err != nil {
		return nil
	}
	return engines
}

func (darwinVoice) StartVoice(ctx context.Context, engine string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cEngine := C.CString(engine)
	defer C.free(unsafe.Pointer(cEngine))
	var cErr *C.char
	if C.al_voice_start(cEngine, &cErr) == 0 {
		msg := "voice input could not start"
		if cErr != nil {
			msg = C.GoString(cErr)
			C.free(unsafe.Pointer(cErr))
		}
		return errors.New(msg)
	}
	return nil
}

func (darwinVoice) StopVoice(context.Context) error {
	C.al_voice_stop()
	return nil
}

func (darwinVoice) CancelVoice(context.Context) error {
	C.al_voice_cancel()
	return nil
}

// alGoVoiceEvent receives one native voice event as JSON. Go validates it before the page
// sees it, so the WebView only ever receives known event types, engines and bounded text.
//
//export alGoVoiceEvent
func alGoVoiceEvent(raw *C.char, n C.size_t) {
	s := getActiveShell()
	if s == nil || raw == nil || n == 0 {
		return
	}
	ev, ok := app.ParseVoiceEvent(C.GoBytes(unsafe.Pointer(raw), C.int(n)))
	if !ok {
		return
	}
	voiceSinkMu.RLock()
	sink := voiceSink
	voiceSinkMu.RUnlock()
	if sink != nil {
		sink(ev)
		return
	}
	s.Notify(app.Notice{Kind: "voice.event", Payload: ev})
}
