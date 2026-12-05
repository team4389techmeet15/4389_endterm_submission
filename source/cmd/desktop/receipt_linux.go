//go:build linux

package main

/*
#include <stdlib.h>
#include "shell_linux.h"
*/
import "C"

import (
	"context"
	"errors"
	"unsafe"
)

// SaveReceipt opens the native Save dialog for a receipt built by the core.
func (s *linuxShell) SaveReceipt(ctx context.Context, name, text string) (bool, error) {
	if err := s.acquirePrompt(ctx); err != nil {
		return false, err
	}
	defer s.releasePrompt()
	id := s.nextPromptID.Add(1)
	ch := make(chan int, 1)
	s.mu.Lock()
	s.saves[id] = ch
	s.mu.Unlock()
	cName, cText := C.CString(name), C.CString(text)
	C.al_save_receipt(C.uint64_t(id), cName, cText)
	C.free(unsafe.Pointer(cName))
	C.free(unsafe.Pointer(cText))
	select {
	case status := <-ch:
		if status < 0 {
			return false, errors.New("receipt save failed")
		}
		return status == 1, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.saves, id)
		s.mu.Unlock()
		C.al_cancel_save_receipt(C.uint64_t(id))
		return false, ctx.Err()
	}
}

//export alGoSaveDone
func alGoSaveDone(reqID C.uint64_t, status C.int) {
	s := getActiveShell()
	if s == nil {
		return
	}
	s.mu.Lock()
	ch := s.saves[uint64(reqID)]
	delete(s.saves, uint64(reqID))
	s.mu.Unlock()
	if ch != nil {
		ch <- int(status)
	}
}
