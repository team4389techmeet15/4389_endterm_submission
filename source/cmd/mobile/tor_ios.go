//go:build ios

package main

/*
#cgo CFLAGS: -I${SRCDIR}/../../mobile/native/include
#include <stdlib.h>
#include "al_native.h"
*/
import "C"

import (
	"errors"
	"unsafe"
)

// artiTor is Arti in this process (mobile/native). The Xcode project links libal_native.a,
// which scripts/build-ios-core.sh builds, next to this core.
type artiTor struct{}

func newTorEngine() torEngine { return artiTor{} }

func (artiTor) start(stateDir, cacheDir string) error {
	s, c := C.CString(stateDir), C.CString(cacheDir)
	defer C.free(unsafe.Pointer(s))
	defer C.free(unsafe.Pointer(c))
	switch C.al_arti_start(s, c) {
	case 0:
		return nil
	case -2:
		return errors.New("tor is already running")
	default:
		return errors.New("tor did not start")
	}
}

func (artiTor) status() (serviceState, uint16, int) {
	var port C.uint16_t
	var pct C.uint8_t
	state := C.al_arti_status(&port, &pct)
	switch state {
	case C.AL_ARTI_STARTING:
		return stateStarting, 0, int(pct)
	case C.AL_ARTI_READY:
		return stateReady, uint16(port), 100
	case C.AL_ARTI_FAILED:
		return stateFailed, 0, 0
	}
	return stateOff, 0, 0
}

func (artiTor) stop() { C.al_arti_stop() }
