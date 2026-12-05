//go:build darwin

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// logMaxBytes and logKeepBytes: a log past 10 MiB is cut to its last 1 MiB
	// (refs/pr/10:cmd/desktop/helpers/common.sh:24-25).
	logMaxBytes  = 10 << 20
	logKeepBytes = 1 << 20
	// stoppedMaxAge is how long the data and log of a service that is off
	// stay after their last change.
	stoppedMaxAge = 7 * 24 * time.Hour
	// housekeepEvery is the time between housekeeping rounds.
	housekeepEvery = 10 * time.Minute
)

// keptData are the services whose data housekeeping never deletes: the chain
// state of the local test network and the detector's files.
var keptData = map[string]bool{serviceLocalnet: true, serviceDetector: true}

// housekeep cuts long logs and deletes the old data of services that are off.
// It holds mu, so no service starts while its folder is deleted.
func (s *supervisor) housekeep(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pruneStopped(s.paths.Data, func(name string) bool {
		svc, ok := s.services[name]
		return ok && svc.on
	}, now, stoppedMaxAge)
	logs := filepath.Join(s.paths.Data, "logs")
	for _, name := range serviceOrder {
		rotateLog(filepath.Join(logs, name+".log"))
	}
	rotateLog(filepath.Join(logs, "helperhost.log"))
}

// housekeepLoop runs housekeeping now and every housekeepEvery.
func housekeepLoop(s *supervisor) {
	for {
		s.housekeep(time.Now())
		time.Sleep(housekeepEvery)
	}
}

// pruneStopped deletes the data folder <data>/<name> and the log
// <data>/logs/<name>.log of each service that is not running and whose folder
// and log have not changed for maxAge. It never touches the services in
// keptData.
func pruneStopped(data string, running func(string) bool, now time.Time, maxAge time.Duration) {
	for _, name := range serviceOrder {
		if keptData[name] || running(name) {
			continue
		}
		dir := filepath.Join(data, name)
		logFile := filepath.Join(data, "logs", name+".log")
		newest, exists := newestChange(dir)
		if st, err := os.Lstat(logFile); err == nil {
			exists = true
			if st.ModTime().After(newest) {
				newest = st.ModTime()
			}
		}
		if !exists || now.Sub(newest) < maxAge {
			continue
		}
		log.Printf("%s: deleting data unchanged for %v", name, maxAge)
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("%s: delete data: %v", name, err)
		}
		if err := os.Remove(logFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Printf("%s: delete log: %v", name, err)
		}
	}
}

// newestChange is the latest modification time of path or anything in it.
// It does not follow symbolic links.
func newestChange(path string) (newest time.Time, exists bool) {
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		exists = true
		if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest, exists
}

// rotateLog cuts the log at path to its last logKeepBytes once it is past
// logMaxBytes. It keeps the file, so a service that appends to it goes on.
func rotateLog(path string) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		log.Printf("rotate %s: %v", filepath.Base(path), err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= logMaxBytes {
		return
	}
	tail := make([]byte, logKeepBytes)
	if _, err := f.ReadAt(tail, st.Size()-logKeepBytes); err != nil {
		log.Printf("rotate %s: %v", filepath.Base(path), err)
		return
	}
	if err := f.Truncate(0); err != nil {
		log.Printf("rotate %s: %v", filepath.Base(path), err)
		return
	}
	if _, err := f.WriteAt(tail, 0); err != nil {
		log.Printf("rotate %s: %v", filepath.Base(path), err)
	}
}

// A PID record, <Data>/run/<service>.pid, holds the PID of a running service
// and the real path of its executable, one per line. The host writes it at
// each start and deletes it when it reaps the process.

func writePidRecord(runDir, name string, pid int, exe string) error {
	tmp, err := os.CreateTemp(runDir, "."+name+".pid-*")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(strconv.Itoa(pid) + "\n" + exe + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(runDir, name+".pid"))
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// removePidRecord deletes the record of name while it still names pid.
func removePidRecord(runDir, name string, pid int) {
	path := filepath.Join(runDir, name+".pid")
	if got, _, err := readPidRecord(path); err == nil && got == pid {
		os.Remove(path)
	}
}

func readPidRecord(path string) (int, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return 0, "", err
	}
	pidText, exe, ok := strings.Cut(strings.TrimSuffix(string(b), "\n"), "\n")
	pid, err := strconv.Atoi(pidText)
	if !ok || err != nil || pid <= 1 || !filepath.IsAbs(exe) || strings.Contains(exe, "\n") {
		return 0, "", fmt.Errorf("malformed PID record %s", filepath.Base(path))
	}
	return pid, exe, nil
}

// stopOrphans stops the services that a host which ended without stopping
// them left running. For each record in runDir whose PID still runs the
// recorded executable, it sends TERM to that process group and, after
// stopGrace, KILL. It deletes every record. Only one host runs at a time,
// because each holds the socket lock, so no record names a live host's
// service.
func stopOrphans(runDir string) {
	entries, err := os.ReadDir(runDir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("read the PID records: %v", err)
		}
		return
	}
	var wg sync.WaitGroup
	for _, e := range entries {
		path := filepath.Join(runDir, e.Name())
		name, isRecord := strings.CutSuffix(e.Name(), ".pid")
		wg.Go(func() {
			defer os.Remove(path)
			if !isRecord {
				return
			}
			pid, exe, err := readPidRecord(path)
			if err != nil {
				log.Printf("%v", err)
				return
			}
			if now, err := pidPath(pid); err != nil || now != exe {
				return
			}
			log.Printf("%s: stopping process group %d left by an earlier host", name, pid)
			stopGroup(pid, stopGrace)
		})
	}
	wg.Wait()
}

// stopGroup sends TERM to process group pgid, waits up to grace for the group
// to empty, and then sends KILL.
func stopGroup(pgid int, grace time.Duration) {
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		return
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}
