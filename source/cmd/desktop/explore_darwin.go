//go:build darwin && gate

package main

/*
#include "shell_darwin.h"
#include <stdlib.h>
*/
import "C"

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"accesslayer/internal/app"
)

// exploreShell lets a tester drive the real app from stdin. Native dialogs are not shown:
// their exact text is printed, and the tester decides how each is answered.
type exploreShell struct {
	*darwinShell
	dataDir string

	// native shows the real macOS sheets instead of answering from confirmReply/secretReply.
	native bool

	mu           sync.Mutex
	confirmReply bool
	secretReply  []byte // nil means the secret prompt is cancelled
}

func (e *exploreShell) DataDir() (string, error) { return e.dataDir, nil }

func (e *exploreShell) Confirm(ctx context.Context, req app.ConfirmRequest) (bool, error) {
	if e.native {
		fmt.Printf("DIALOG native confirm: %s | %s\n", req.Title, req.Message)
		return e.darwinShell.Confirm(ctx, req)
	}
	e.mu.Lock()
	answer := e.confirmReply
	e.mu.Unlock()
	if req.Sensitive {
		// A secret is never printed, and the harness never claims the user saw it.
		fmt.Printf("DIALOG sensitive confirm (detail withheld) answer=false\n  title: %s\n", req.Title)
		return false, nil
	}
	fmt.Printf("DIALOG confirm destructive=%v answer=%v\n  title: %s\n  message: %s\n  detail: %s\n  buttons: [%s] [%s]\n",
		req.Destructive, answer, req.Title, req.Message, strings.ReplaceAll(req.Detail, "\n", " | "), req.CancelLabel, req.ConfirmLabel)
	return answer, nil
}

func (e *exploreShell) ReadSecret(ctx context.Context, req app.SecretPromptRequest) ([]byte, bool, error) {
	if e.native {
		fmt.Printf("DIALOG native secret: %s\n", req.Title)
		return e.darwinShell.ReadSecret(ctx, req)
	}
	e.mu.Lock()
	reply := append([]byte(nil), e.secretReply...)
	ok := e.secretReply != nil
	e.mu.Unlock()
	fmt.Printf("DIALOG secret answered=%v\n  title: %s\n  message: %s\n  placeholder: %s\n  buttons: [%s] [%s]\n",
		ok, req.Title, req.Message, req.Placeholder, req.CancelLabel, req.ConfirmLabel)
	return reply, ok, nil
}

// runExplore reads one command per line from stdin:
//
//	js <base64>          run script in the app world (tour helpers available), print its result
//	page <base64>        run script in the page world
//	snap <name>          snapshot the WebView in the current appearance
//	appearance light|dark
//	confirm yes|no       answer for later native confirmations (default yes)
//	secret <base64>|cancel
//	quit
func runExplore(shell *darwinShell, ex *exploreShell, outDir string) int {
	select {
	case <-shell.pageLoadedCh:
	case <-time.After(30 * time.Second):
		fmt.Println("ERROR page did not load")
		return 1
	}
	fmt.Println("READY")
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	for in.Scan() {
		cmd, arg, _ := strings.Cut(strings.TrimSpace(in.Text()), " ")
		switch cmd {
		case "js", "page":
			src, err := base64.StdEncoding.DecodeString(arg)
			if err != nil {
				fmt.Println("ERROR bad base64")
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			var res string
			if cmd == "js" {
				res, err = shell.evalAppJS(ctx, tourHelpers+string(src))
			} else {
				res, err = shell.evalJS(ctx, string(src))
			}
			cancel()
			if err != nil {
				fmt.Printf("ERROR %v\n", err)
			} else {
				fmt.Printf("RESULT %s\n", res)
			}
		case "snap":
			path := filepath.Join(outDir, filepath.Base(arg)+".png")
			cPath := C.CString(path)
			ok := C.al_probe_snapshot(cPath)
			C.free(unsafe.Pointer(cPath))
			fmt.Printf("SNAP %v %s\n", ok == 1, filepath.Base(path))
		case "appearance":
			mode := C.int(1)
			if arg == "dark" {
				mode = 2
			}
			C.al_probe_set_appearance(mode)
			time.Sleep(300 * time.Millisecond)
			fmt.Println("OK")
		case "confirm":
			ex.mu.Lock()
			ex.confirmReply = arg == "yes"
			ex.mu.Unlock()
			fmt.Println("OK")
		case "secret":
			ex.mu.Lock()
			if arg == "cancel" {
				ex.secretReply = nil
			} else if v, err := base64.StdEncoding.DecodeString(arg); err == nil {
				ex.secretReply = v
			}
			ex.mu.Unlock()
			fmt.Println("OK")
		case "quit":
			return 0
		default:
			fmt.Printf("ERROR unknown command %q\n", cmd)
		}
	}
	return 0
}

// HelperHost returns nil: an exploration run must not open the real app's helper host or
// stop its services.
func (e *exploreShell) HelperHost() app.HelperHostPort { return nil }
