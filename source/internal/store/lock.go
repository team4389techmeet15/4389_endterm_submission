package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

var (
	// ErrUnsafePath is returned when the data directory or any state file is a symlink or non-regular file.
	ErrUnsafePath = errors.New("store: unsafe symlink or non-regular file")
)

const lockFileName = "state.lock"

var (
	processLocksMu sync.Mutex
	processLocks   = make(map[string]chan struct{})
)

func getProcessSem(canonicalDir string) chan struct{} {
	processLocksMu.Lock()
	defer processLocksMu.Unlock()
	sem, ok := processLocks[canonicalDir]
	if !ok {
		sem = make(chan struct{}, 1)
		processLocks[canonicalDir] = sem
	}
	return sem
}

// FileLocker serializes settings, Keychain, and SQLite mutations across goroutines
// and OS processes using an exclusive flock on <dataDir>/state.lock (DA-07, DA-08).
type FileLocker struct {
	dataDir      string
	canonicalDir string
	lockPath     string
}

// NewFileLocker validates and prepares dataDir (0700, symlink-checked) and returns a FileLocker.
func NewFileLocker(dataDir string) (*FileLocker, error) {
	canonical, err := ensureSafeDataDir(dataDir)
	if err != nil {
		return nil, err
	}
	return &FileLocker{
		dataDir:      dataDir,
		canonicalDir: canonical,
		lockPath:     filepath.Join(canonical, lockFileName),
	}, nil
}

// CanonicalDir returns the symlink-resolved canonical path of dataDir.
func (l *FileLocker) CanonicalDir() string {
	return l.canonicalDir
}

// LockPath returns the path to <dataDir>/state.lock.
func (l *FileLocker) LockPath() string {
	return l.lockPath
}

// WithLock acquires both an in-process mutex and an OS-level exclusive flock on state.lock,
// runs fn, and releases both locks cleanly.
func (l *FileLocker) WithLock(ctx context.Context, fn func() error) error {
	if l == nil {
		return errors.New("store: nil file locker")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Acquire in-process capacity-1 semaphore while respecting context cancellation (zero extra goroutines).
	sem := getProcessSem(l.canonicalDir)
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	if err := checkRegularOrAbsent(l.lockPath); err != nil {
		return err
	}

	fd, err := syscall.Open(l.lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%w: %s", ErrUnsafePath, l.lockPath)
		}
		return fmt.Errorf("store: open lock file: %w", err)
	}
	defer syscall.Close(fd)

	// Verify the opened descriptor is a regular file and enforce 0600 permissions.
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("store: fstat lock file: %w", err)
	}
	if (st.Mode & syscall.S_IFMT) != syscall.S_IFREG {
		return fmt.Errorf("%w: %s", ErrUnsafePath, l.lockPath)
	}
	if err := syscall.Fchmod(fd, 0o600); err != nil {
		return fmt.Errorf("store: chmod lock file: %w", err)
	}

	// Acquire exclusive flock with non-blocking poll so context cancellation works cleanly.
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			return fmt.Errorf("store: flock: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer func() {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
	}()

	return fn()
}

// ensureSafeDataDir creates dataDir with 0700 if missing, rejects symlinks at the target
// leaf, enforces 0700 permissions, and returns its canonical EvalSymlinks path.
func ensureSafeDataDir(dataDir string) (string, error) {
	if dataDir == "" {
		return "", errors.New("store: empty data directory")
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("store: abs data dir: %w", err)
	}
	if info, err := os.Lstat(absDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("%w: %s", ErrUnsafePath, absDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("store: stat data dir: %w", err)
	} else {
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return "", fmt.Errorf("store: create data dir: %w", err)
		}
	}
	// Re-check via Lstat after creation to narrow TOCTOU.
	info, err := os.Lstat(absDir)
	if err != nil {
		return "", fmt.Errorf("store: lstat data dir: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrUnsafePath, absDir)
	}
	if err := os.Chmod(absDir, 0o700); err != nil {
		return "", fmt.Errorf("store: chmod data dir: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return "", fmt.Errorf("store: canonicalize data dir: %w", err)
	}
	return canonical, nil
}

// checkRegularOrAbsent rejects any existing symlink or non-regular file at path.
func checkRegularOrAbsent(p string) error {
	info, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("store: lstat %s: %w", filepath.Base(p), err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrUnsafePath, p)
	}
	return nil
}

func ensureRegularFile0600(p string) error {
	if err := checkRegularOrAbsent(p); err != nil {
		return err
	}
	fd, err := syscall.Open(p, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%w: %s", ErrUnsafePath, p)
		}
		return fmt.Errorf("store: create %s: %w", filepath.Base(p), err)
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return err
	}
	if (st.Mode & syscall.S_IFMT) != syscall.S_IFREG {
		return fmt.Errorf("%w: %s", ErrUnsafePath, p)
	}
	return syscall.Fchmod(fd, 0o600)
}

func tightenFileModeIfPresent(p string) error {
	info, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrUnsafePath, p)
	}
	return os.Chmod(p, 0o600)
}
