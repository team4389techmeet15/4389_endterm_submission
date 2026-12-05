//go:build darwin

package main

/*
#cgo darwin LDFLAGS: -framework Security
#include <stdlib.h>
#include "shell_darwin.h"
*/
import "C"

import (
	"errors"
	"io"
	"os"
	"unsafe"

	"accesslayer/internal/app"
)

// helperHostLauncher asks macOS to open the bundled helper host, and connects
// to it only after macOS confirms its identity (design 5.1, 5.2).
type helperHostLauncher struct{}

var _ app.HelperHostPort = helperHostLauncher{}

func (helperHostLauncher) OpenHelperHost() error {
	var cErr *C.char
	ok := C.al_open_helper_host(&cErr)
	if cErr != nil {
		defer C.free(unsafe.Pointer(cErr))
	}
	if ok == 0 {
		msg := "macOS did not open the helper host"
		if cErr != nil {
			msg = C.GoString(cErr)
		}
		return errors.New(msg)
	}
	return nil
}

// ConnectHelperHost connects to the lease socket in the app's container. In
// the App Sandbox, HOME is the container's Data folder.
func (helperHostLauncher) ConnectHelperHost() (io.ReadWriteCloser, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	path, err := helperHostSocketPath(home)
	if err != nil {
		return nil, err
	}
	return connectHelperHostAt(path)
}

func connectHelperHostAt(path string) (io.ReadWriteCloser, error) {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	var fd C.int
	var cErr *C.char
	rc := C.al_helper_host_connect(cPath, &fd, &cErr)
	if cErr != nil {
		defer C.free(unsafe.Pointer(cErr))
	}
	switch rc {
	case 0:
		// The descriptor is non-blocking, so the file takes deadlines.
		return os.NewFile(uintptr(fd), "helper host"), nil
	case 1:
		return nil, app.ErrHelperHostNotRunning
	case 2:
		return nil, app.ErrHelperHostUnverified
	default:
		msg := "could not connect to the helper host"
		if cErr != nil {
			msg += ": " + C.GoString(cErr)
		}
		return nil, errors.New(msg)
	}
}

// peerMatches reports whether the process at the other end of the Unix socket
// fd has a valid signature, the cdhash want, and runs from the real path
// wantPath. It is the check that connectHelperHostAt makes against the
// bundled helper, for a caller that holds the expected identity.
func peerMatches(fd int, want []byte, wantPath string) bool {
	if len(want) == 0 {
		return false
	}
	cPath := C.CString(wantPath)
	defer C.free(unsafe.Pointer(cPath))
	return C.al_peer_matches_identity(C.int(fd), unsafe.Pointer(&want[0]), C.size_t(len(want)), cPath) == 1
}

// HelperHost gives the app the bundled helper host.
func (s *darwinShell) HelperHost() app.HelperHostPort { return helperHostLauncher{} }
