//go:build darwin

package main

/*
#include <fcntl.h>
#include <stdlib.h>

// This C code calls only openat, which the Go standard library does not
// offer on macOS, and free.

static int al_openat(int dirfd, const char *name, int flags) {
	return openat(dirfd, name, flags | O_NOFOLLOW | O_CLOEXEC);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// openBeneath opens rel, a relative path below the folder root, one part at
// a time with O_NOFOLLOW. A link at any part below root fails, also one put
// there after an earlier check, because each part is opened through the
// descriptor of the folder above it. Each part but the last must be a
// folder. flags apply to the last part.
func openBeneath(root, rel string, flags int) (*os.File, error) {
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return nil, fmt.Errorf("%q is not a plain relative path", rel)
		}
	}
	dir, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	// Fd puts dir in blocking mode, which a folder does not mind.
	cur := int(dir.Fd())
	defer dir.Close()
	for i, p := range parts {
		last := i == len(parts)-1
		f := syscall.O_RDONLY | syscall.O_DIRECTORY
		if last {
			f = flags
		}
		name := C.CString(p)
		fd, err := C.al_openat(C.int(cur), name, C.int(f))
		C.free(unsafe.Pointer(name))
		if cur != int(dir.Fd()) {
			syscall.Close(cur)
		}
		if fd < 0 {
			if errors.Is(err, syscall.ELOOP) {
				return nil, fmt.Errorf("%s is a link", filepath.Join(parts[:i+1]...))
			}
			return nil, err
		}
		if last {
			return os.NewFile(uintptr(fd), filepath.Join(root, rel)), nil
		}
		cur = int(fd)
	}
	return nil, errors.New("unreachable")
}
