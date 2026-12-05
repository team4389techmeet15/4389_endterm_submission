// Package tripwire guards every file that cmd/inspect writes
// (docs/design/observability-replay.md, Sections 7.7, 7.9 and 7.10). Check runs the secret
// and address detectors of internal/privacy/secret over a file, and Write writes the file
// only when they find nothing.
package tripwire

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"accesslayer/internal/privacy/secret"
)

// Error is the error of a file in which a detector found a secret or a raw address. Kinds
// names what the detectors found, never the value.
type Error struct {
	Kinds []string
}

func (e *Error) Error() string {
	return "privacy tripwire: the file holds " + strings.Join(e.Kinds, ", ") + "; nothing was written"
}

// ErrNotRegular is the error of writing over a path that exists and is not a regular file.
var ErrNotRegular = errors.New("the output path exists and is not a regular file")

// ErrExists is the error of writing over a file that exists without Options.Force.
var ErrExists = errors.New("the output file exists; pass --force to replace it")

// ErrProtected is the error of writing to a database that the command has open, or to one
// of its sidecar files. No option lifts it.
var ErrProtected = errors.New("the output path is a database that this command reads, or one of its sidecar files")

// Options are the rules of one write.
type Options struct {
	// Force replaces an existing regular file.
	Force bool
	// Databases are the database files the command has open. Write never writes to one of
	// them or to their -wal, -shm, -journal or lock files.
	Databases []string
}

// KindLongHex is the kind of a run of 64 or more hex digits.
const KindLongHex = "long_hex"

// longHex is a run of 64 or more hex digits, whatever its label: a full config hash, a
// request digest, a destination fingerprint or a key. No file export holds one; a file
// prints the 12-digit short form of a config hash.
var longHex = regexp.MustCompile(`[0-9A-Fa-f]{64,}`)

// Check runs each detector over the whole file and over each unit, one value of the file
// that stands alone, such as a text node of a page or a line of a YAML or JSON file. The
// phrase detectors count only inside one unit: their tokenizer skips markup and
// punctuation, so over the whole file the words of values side by side, such as a column of
// "(unknown)" tool names, read as one run.
func Check(file string, units []string) error {
	seen := map[string]bool{}
	add := func(fs []secret.Finding, phrases bool) {
		for _, f := range fs {
			if phrases || f.Kind != secret.SeedPhrase && f.Kind != secret.SLIP39Share {
				seen[string(f.Kind)] = true
			}
		}
	}
	add(secret.Find(file, nil), false)
	add(secret.FindAddresses(file), false)
	if secret.ContainsCardCredential(file) {
		seen["card_credential"] = true
	}
	if longHex.MatchString(file) {
		seen[KindLongHex] = true
	}
	for _, u := range units {
		add(secret.Find(u, nil), true)
		add(secret.FindAddresses(u), true)
		if secret.ContainsCardCredential(u) {
			seen["card_credential"] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	kinds := make([]string, 0, len(seen))
	for k := range seen {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	return &Error{Kinds: kinds}
}

// Lines returns the lines of a file that holds one value on each line.
func Lines(file string) []string {
	return strings.Split(file, "\n")
}

// Write runs Check over data and writes it to path through a temporary file in the same
// directory, so a failure leaves no partial file. It never writes to a protected path, never
// replaces a path that is not a regular file, and replaces a regular file only with Force.
func Write(path string, data []byte, units []string, o Options) error {
	if err := Check(string(data), units); err != nil {
		return err
	}
	if err := Target(path, o); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".inspect-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// Target checks the rules of Write that concern path alone, so a command can refuse a
// target before it does the work whose output it writes.
func Target(path string, o Options) error {
	fi, err := os.Lstat(path)
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	case protected(path, fi, o.Databases):
		return ErrProtected
	case fi != nil && !fi.Mode().IsRegular():
		return ErrNotRegular
	case fi != nil && !o.Force:
		return ErrExists
	}
	return nil
}

// lockFile is the name of the lock file that the app keeps next to its database.
const lockFile = "state.lock"

// protected reports whether path, whose Lstat is fi (nil when it does not exist), names one
// of the databases or one of their sidecar files: by resolved path, compared without letter
// case because the file system may ignore it, or by file identity.
func protected(path string, fi fs.FileInfo, databases []string) bool {
	target := resolve(path)
	var targetInfo fs.FileInfo
	if fi != nil {
		targetInfo, _ = os.Stat(path)
	}
	for _, db := range databases {
		if db == "" {
			continue
		}
		for _, p := range []string{db, db + "-wal", db + "-shm", db + "-journal", filepath.Join(filepath.Dir(db), lockFile)} {
			if strings.EqualFold(target, resolve(p)) {
				return true
			}
			if targetInfo == nil {
				continue
			}
			if pi, err := os.Stat(p); err == nil && os.SameFile(targetInfo, pi) {
				return true
			}
		}
	}
	return false
}

// resolve is the absolute path of p with every symbolic link evaluated, in its directory
// and, when it exists, in p itself.
func resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	dir, base := filepath.Split(abs)
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(r, base)
	}
	return abs
}
