//go:build darwin

package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// torCookieSize is the size of Tor's control cookie.
	torCookieSize = 32
	// torControlTimeout bounds one bootstrap check.
	torControlTimeout = 5 * time.Second
	// maxTorReply bounds what one bootstrap check reads.
	maxTorReply = 64 << 10
)

// torSpec runs the bundled Tor on two picked ports, SOCKS first and control
// second. Tor is ready only at bootstrap progress 100.
func torSpec() serviceSpec {
	return serviceSpec{
		ports:   2,
		program: func(p paths) string { return filepath.Join(p.HostContents, "MacOS", "tor") },
		files: func(in startInput) error {
			_, _, err := writeTorrc(torDir(in.paths), in.paths.HostContents, in.ports[0], in.ports[1], in.hostPID)
			return err
		},
		argv: func(in startInput) ([]string, error) {
			dir := torDir(in.paths)
			return torArgv(in.paths, filepath.Join(dir, "torrc"), filepath.Join(dir, "torrc-defaults"), in.ports[0], in.ports[1]), nil
		},
		ready: func(ctx context.Context, in startInput, _ int) (int, bool, string) {
			progress, err := torBootstrap(ctx, in.ports[1], in.paths.Data, torCookiePath)
			if err != nil {
				return 0, false, ""
			}
			return progress, progress == 100, ""
		},
	}
}

func torDir(p paths) string { return filepath.Join(p.Data, serviceTor) }

// torCookiePath is Tor's control cookie, relative to the data folder.
const torCookiePath = serviceTor + "/data/control_auth_cookie"

// writeTorrc writes <dir>/torrc, owner-only, and an empty
// <dir>/torrc-defaults, which Tor reads in place of the Tor Browser defaults
// of the bundle. The control port takes only the cookie in <dir>/data, and
// Tor exits by itself when process ownerPID ends.
func writeTorrc(dir, hostContents string, socks, control, ownerPID int) (torrc, defaults string, err error) {
	for _, p := range []string{dir, hostContents} {
		if !filepath.IsAbs(p) {
			return "", "", errors.New("torrc paths must be absolute")
		}
		// A torrc value runs to the end of its line, and '#' starts a
		// comment, so these characters would change the configuration.
		if strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '#' || r == '"' || r == '\\' }) {
			return "", "", errors.New("a torrc path holds a character the torrc cannot hold")
		}
	}
	data := filepath.Join(dir, "data")
	for _, d := range []string{dir, data} {
		if err := ownerOnlyDir(d); err != nil {
			return "", "", err
		}
	}
	lines := []string{
		"DataDirectory " + data,
		fmt.Sprintf("SocksPort 127.0.0.1:%d IsolateSOCKSAuth", socks),
		fmt.Sprintf("ControlPort 127.0.0.1:%d", control),
		"CookieAuthentication 1",
		"CookieAuthFile " + filepath.Join(data, "control_auth_cookie"),
		fmt.Sprintf("__OwningControllerProcess %d", ownerPID),
		"ClientOnly 1",
		"GeoIPFile " + filepath.Join(hostContents, "Resources", "tor", "geoip"),
		"GeoIPv6File " + filepath.Join(hostContents, "Resources", "tor", "geoip6"),
		"Log notice stdout",
	}
	torrc = filepath.Join(dir, "torrc")
	defaults = filepath.Join(dir, "torrc-defaults")
	if err := writeOwnerOnly(torrc, []byte(strings.Join(lines, "\n")+"\n")); err != nil {
		return "", "", err
	}
	if err := writeOwnerOnly(defaults, nil); err != nil {
		return "", "", err
	}
	return torrc, defaults, nil
}

// torArgv starts Tor under its Seatbelt profile with only the given torrc
// and defaults file.
func torArgv(p paths, torrc, defaults string, socks, control int) []string {
	return []string{
		"/usr/bin/sandbox-exec", "-f", filepath.Join(p.HostContents, "Resources", "sandbox", "tor.sb"),
		"-D", "HELPERS=" + p.HostContents,
		"-D", "STATE=" + torDir(p),
		"-D", "PORT=" + strconv.Itoa(socks),
		"-D", "CONTROL_PORT=" + strconv.Itoa(control),
		filepath.Join(p.HostContents, "MacOS", "tor"),
		"-f", torrc,
		"--defaults-torrc", defaults,
	}
}

// parseBootstrapProgress reads PROGRESS from the status/bootstrap-phase line
// of a GETINFO reply.
func parseBootstrapProgress(reply string) (int, error) {
	phase, ok := strings.CutPrefix(reply, "250-status/bootstrap-phase=")
	if !ok {
		phase, ok = strings.CutPrefix(reply, "250 status/bootstrap-phase=")
	}
	if !ok {
		return 0, errors.New("not a bootstrap phase reply")
	}
	for _, f := range strings.Fields(phase) {
		v, ok := strings.CutPrefix(f, "PROGRESS=")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 100 {
			return 0, errors.New("PROGRESS is not 0 to 100")
		}
		return n, nil
	}
	return 0, errors.New("the bootstrap phase has no PROGRESS")
}

// torBootstrap authenticates to Tor's control port with the cookie at cookie,
// a path relative to the folder root, and returns its bootstrap progress.
func torBootstrap(ctx context.Context, control int, root, cookie string) (int, error) {
	secret, err := readCookie(root, cookie)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, torControlTimeout)
	defer cancel()
	conn, err := dialLoopback(ctx, control)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	r := bufio.NewReader(io.LimitReader(conn, maxTorReply))
	readLine := func() (string, error) {
		line, err := r.ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err
	}

	if _, err := io.WriteString(conn, "AUTHENTICATE "+hex.EncodeToString(secret)+"\r\n"); err != nil {
		return 0, err
	}
	line, err := readLine()
	if err != nil {
		return 0, err
	}
	if line != "250 OK" {
		return 0, errors.New("tor refused the control cookie")
	}
	if _, err := io.WriteString(conn, "GETINFO status/bootstrap-phase\r\n"); err != nil {
		return 0, err
	}
	progress, found := 0, false
	for {
		line, err := readLine()
		if err != nil {
			return 0, err
		}
		if !strings.HasPrefix(line, "250") {
			return 0, errors.New("tor refused GETINFO status/bootstrap-phase")
		}
		if line == "250 OK" {
			break
		}
		if p, err := parseBootstrapProgress(line); err == nil {
			progress, found = p, true
		}
	}
	if !found {
		return 0, errors.New("tor sent no bootstrap phase")
	}
	return progress, nil
}

// readCookie reads Tor's control cookie at rel, below the folder root. Tor can
// write in its data folder, and the host has no sandbox, so a link there could
// point the host at a file of the user's, a FIFO could block it, and a device
// could fill its memory. No part of rel may be a link, and the cookie must be
// a regular file of exactly torCookieSize bytes. The host reads no more.
func readCookie(root, rel string) ([]byte, error) {
	f, err := openBeneath(root, rel, os.O_RDONLY|syscall.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() != torCookieSize {
		return nil, fmt.Errorf("the control cookie is not a regular file of %d bytes", torCookieSize)
	}
	cookie, err := io.ReadAll(io.LimitReader(f, torCookieSize+1))
	if err != nil {
		return nil, err
	}
	if len(cookie) != torCookieSize {
		return nil, fmt.Errorf("the control cookie has %d bytes", len(cookie))
	}
	return cookie, nil
}

// writeOwnerOnly replaces path with body through a temporary file, mode 0600.
func writeOwnerOnly(path string, body []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}
