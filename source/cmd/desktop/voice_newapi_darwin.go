//go:build darwin && speechanalyzer

package main

// Builds with the "speechanalyzer" tag link the Swift library built from
// cmd/desktop/speechanalyzer/voice_newapi.swift (DA-60). It adds the voice engine
// "apple-new-en-US": Apple's SpeechAnalyzer and SpeechTranscriber with no hints. The library is
// compiled for macOS 14 with availability checks, so the app still starts on macOS 14 and 15 and
// reports the engine as unavailable there. scripts/build-voice-newapi-lib.sh builds it, and
// scripts/build-macos-app.sh adds this tag and the library paths when VOICE_NEWAPI_LIB_DIR is set.

/*
#cgo darwin CFLAGS: -DAL_NEWAPI
#cgo darwin LDFLAGS: -lalvoicenewapi -framework Speech -framework AVFoundation -framework CoreMedia
*/
import "C"
