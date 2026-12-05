//go:build ios

package main

/*
#cgo CFLAGS: -I${SRCDIR}/../../mobile/native/include
#include <stdlib.h>
#include <string.h>
#include "al_native.h"
*/
import "C"

import (
	"errors"
	"unsafe"
)

// nativeDetector is the privacy detector in this process (mobile/native/src/detector.rs).
type nativeDetector struct{}

func newDetectorEngine() detectorEngine { return nativeDetector{} }

func (nativeDetector) start(modelDir, keyHex string) error {
	d, k := C.CString(modelDir), C.CString(keyHex)
	defer C.free(unsafe.Pointer(d))
	defer func() {
		// The key is a credential: clear the C copy before freeing it.
		C.memset(unsafe.Pointer(k), 0, C.size_t(len(keyHex)))
		C.free(unsafe.Pointer(k))
	}()
	switch C.al_detector_start(d, k) {
	case 0:
		return nil
	case -2:
		return errors.New("the detector is already running")
	default:
		return errors.New("the detector did not start")
	}
}

func (nativeDetector) status() (serviceState, uint16) {
	var port C.uint16_t
	switch C.al_detector_status(&port) {
	case C.AL_DETECTOR_STARTING:
		return stateStarting, 0
	case C.AL_DETECTOR_READY:
		return stateReady, uint16(port)
	case C.AL_DETECTOR_FAILED:
		return stateFailed, 0
	}
	return stateOff, 0
}

func (nativeDetector) stop() { C.al_detector_stop() }
