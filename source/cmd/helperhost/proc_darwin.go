//go:build darwin

package main

/*
#include <libproc.h>

// This C code calls only libproc.
*/
import "C"

import (
	"fmt"
	"unsafe"
)

// pidPath returns the path of the executable that process pid runs now, with
// symbolic links resolved.
func pidPath(pid int) (string, error) {
	buf := make([]byte, C.PROC_PIDPATHINFO_MAXSIZE)
	n, err := C.proc_pidpath(C.int(pid), unsafe.Pointer(&buf[0]), C.uint32_t(len(buf)))
	if n <= 0 {
		return "", fmt.Errorf("proc_pidpath %d: %v", pid, err)
	}
	return string(buf[:n]), nil
}
