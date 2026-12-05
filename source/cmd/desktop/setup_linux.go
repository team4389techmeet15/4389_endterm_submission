//go:build linux && !devserver

package main

// Setup file import on Linux (Proposal DA-78). scripts/setup-linux.sh writes
// $XDG_CONFIG_HOME/verity/setup.json (default ~/.config/verity/setup.json). At start the app
// reads it, and when its content changed since the last answer, internal/app asks once in a
// native dialog before it saves anything.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"accesslayer/internal/app"
	"accesslayer/internal/secrets"
)

const (
	setupStampName    = "setup-applied.sha256"
	maxTokenFileBytes = 256
)

// setupFilePath is $XDG_CONFIG_HOME/verity/setup.json, or ~/.config/verity/setup.json.
func setupFilePath() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" || !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "verity", "setup.json"), nil
}

// readPrivateFile reads a regular file that this user owns and that no other user can
// write, or, with secret, read. It refuses a symbolic link at the last part of the path.
func readPrivateFile(path string, limit int64, secret bool) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("%s belongs to another user", path)
	}
	mask := fs.FileMode(0o022)
	if secret {
		mask = 0o077
	}
	if fi.Mode().Perm()&mask != 0 {
		return nil, fmt.Errorf("%s has mode %v; run chmod %s on it", path, fi.Mode().Perm(), map[bool]string{true: "600", false: "644"}[secret])
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		secrets.Wipe(data)
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return data, nil
}

// applySetupFile runs once at start. Problems go to stderr and to nothing else: the file is
// optional, and the user can always set the same things in Settings.
func applySetupFile(ctx context.Context, api *app.API, dataDir string) {
	if api == nil || dataDir == "" {
		return
	}
	path, err := setupFilePath()
	if err != nil {
		return
	}
	data, err := readPrivateFile(path, app.MaxSetupFileBytes, false)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "setup file not used: %v\n", err)
		return
	}
	f, err := app.ParseSetupFile(data)
	if err != nil {
		fmt.Fprintf(os.Stderr, "setup file not used: %s: %v\n", path, err)
		return
	}
	var token []byte
	if d := f.Detector; d != nil && d.TokenFile != "" {
		if !filepath.IsAbs(d.TokenFile) {
			fmt.Fprintf(os.Stderr, "setup file not used: detector tokenFile must be an absolute path\n")
			return
		}
		token, err = readPrivateFile(d.TokenFile, maxTokenFileBytes, true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "setup file not used: detector token: %v\n", err)
			return
		}
		defer secrets.Wipe(token)
	}

	// The stamp covers the token too, so a new pairing token asks again.
	h := sha256.New()
	h.Write(data)
	h.Write([]byte{0})
	h.Write(token)
	sum := hex.EncodeToString(h.Sum(nil))
	stampPath := filepath.Join(dataDir, setupStampName)
	if old, err := os.ReadFile(stampPath); err == nil && strings.TrimSpace(string(old)) == sum {
		return
	}

	rep, err := app.ApplySetup(ctx, api, f, token)
	if err != nil {
		fmt.Fprintf(os.Stderr, "setup file not applied: %v\n", err)
		return
	}
	for _, item := range rep.Applied {
		fmt.Fprintf(os.Stderr, "setup: %s saved\n", item)
	}
	for _, fail := range rep.Failed {
		fmt.Fprintf(os.Stderr, "setup: %s not saved: %s\n", fail.Item, fail.Message)
	}
	// A declined file, or one that applied in full, is not asked about again until it
	// changes. After a failure the app asks again at the next start.
	if rep.Declined || len(rep.Failed) == 0 {
		if err := os.WriteFile(stampPath, []byte(sum+"\n"), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "setup: could not save %s: %v\n", stampPath, err)
		}
	}
}
