//go:build darwin

package main

/*
#include <stdlib.h>
#include "shell_darwin.h"
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"unsafe"

	"accesslayer/internal/app"
)

// SaveReceipt opens the plain-text receipt as a PDF in Preview, where the user saves it. The
// core prefers OpenReceipt; the sandbox lets the app write only inside its container (DA-31).
func (s *darwinShell) SaveReceipt(ctx context.Context, name, text string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cName, cText := C.CString(name), C.CString(text)
	defer C.free(unsafe.Pointer(cName))
	defer C.free(unsafe.Pointer(cText))
	if C.al_open_receipt_pdf(cName, cText) != 0 {
		return false, errors.New("receipt could not be opened")
	}
	return true, nil
}

// OpenReceipt lays the receipt out like the app's printed receipt and opens it in Preview.
func (s *darwinShell) OpenReceipt(ctx context.Context, name string, doc app.ReceiptDocument) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return false, err
	}
	cName, cJSON := C.CString(name), C.CString(string(raw))
	defer C.free(unsafe.Pointer(cName))
	defer C.free(unsafe.Pointer(cJSON))
	if C.al_open_receipt_doc(cName, cJSON) != 0 {
		return false, errors.New("receipt could not be opened")
	}
	return true, nil
}
