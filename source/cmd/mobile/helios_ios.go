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

// nativeHelios is Helios in this process (mobile/native).
type nativeHelios struct{}

func newHeliosEngine() heliosEngine { return nativeHelios{} }

func (nativeHelios) start(dataDir, execution, consensus, checkpoint string) error {
	args := []*C.char{C.CString(dataDir), C.CString(execution), C.CString(consensus), C.CString(checkpoint)}
	defer func() {
		for _, a := range args {
			C.free(unsafe.Pointer(a))
		}
	}()
	switch C.al_helios_start(args[0], args[1], args[2], args[3]) {
	case 0:
		return nil
	case -2:
		return errors.New("helios is already running")
	default:
		return errors.New("helios did not start")
	}
}

func (nativeHelios) status() (serviceState, uint16) {
	var port C.uint16_t
	switch C.al_helios_status(&port) {
	case C.AL_HELIOS_STARTING:
		return stateStarting, 0
	case C.AL_HELIOS_READY:
		return stateReady, uint16(port)
	case C.AL_HELIOS_FAILED:
		return stateFailed, 0
	}
	return stateOff, 0
}

func (nativeHelios) stop() { C.al_helios_stop() }
