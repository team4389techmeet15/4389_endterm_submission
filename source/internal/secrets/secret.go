package secrets

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const redactedText = "[REDACTED]"

var (
	// ErrNotFound indicates no logical secret exists for the requested ID.
	ErrNotFound = errors.New("secrets: not found")
	// ErrUserDenied indicates the user declined an OS Keychain access prompt.
	ErrUserDenied = errors.New("secrets: access denied by user")
	// ErrLocked indicates the OS Keychain is locked or non-interactive.
	ErrLocked = errors.New("secrets: keychain is locked")
	// ErrUnavailable indicates the OS Keychain backend is unavailable or failed.
	ErrUnavailable = errors.New("secrets: store unavailable")
	// ErrInvalidID indicates a logical secret ID is not a 128-bit lowercase hex identifier.
	ErrInvalidID = errors.New("secrets: invalid logical secret id")
)

// Secret holds sensitive bytes in memory and refuses accidental logging or serialization (DA-08).
type Secret struct {
	raw []byte
}

// New copies raw into a new Secret without mutating the caller's slice.
func New(raw []byte) *Secret {
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return &Secret{raw: cp}
}

// Take copies raw into a new Secret and immediately zeroes raw.
func Take(raw []byte) *Secret {
	s := New(raw)
	Wipe(raw)
	return s
}

// Wipe overwrites b with zeroes.
func Wipe(b []byte) {
	clear(b)
}

// Len returns the byte length of the secret.
func (s *Secret) Len() int {
	if s == nil {
		return 0
	}
	return len(s.raw)
}

// Bytes returns a fresh copy of the secret bytes. Callers must Wipe the returned slice after use.
func (s *Secret) Bytes() []byte {
	if s == nil || len(s.raw) == 0 {
		return nil
	}
	cp := make([]byte, len(s.raw))
	copy(cp, s.raw)
	return cp
}

// Expose passes a temporary copy of the secret bytes to fn and wipes that copy on return.
func (s *Secret) Expose(fn func([]byte) error) error {
	if fn == nil {
		return nil
	}
	buf := s.Bytes()
	defer Wipe(buf)
	return fn(buf)
}

// Equal performs a constant-time equality comparison between two secrets.
func (s *Secret) Equal(other *Secret) bool {
	var a, b []byte
	if s != nil {
		a = s.raw
	}
	if other != nil {
		b = other.raw
	}
	return subtle.ConstantTimeCompare(a, b) == 1
}

// Zero wipes the secret's internal bytes.
func (s *Secret) Zero() {
	if s == nil {
		return
	}
	Wipe(s.raw)
	s.raw = nil
}

func (s Secret) String() string                { return redactedText }
func (s Secret) GoString() string              { return redactedText }
func (s Secret) Format(f fmt.State, verb rune) { _, _ = f.Write([]byte(redactedText)) }
func (s Secret) MarshalText() ([]byte, error)  { return []byte(redactedText), nil }
func (s Secret) MarshalJSON() ([]byte, error)  { return []byte(`"` + redactedText + `"`), nil }

// NewID generates a 128-bit cryptographically random lowercase hex logical secret ID. It
// never returns a kept ID, so the orphan sweep still deletes every unreferenced random one.
func NewID() (string, error) {
	for {
		var raw [16]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
		if id := hex.EncodeToString(raw[:]); !IsKeptID(id) {
			return id, nil
		}
	}
}

// keptMarker starts every kept ID: "keep" in hex.
const keptMarker = "6b656570"

// KeptID is the fixed ID of a secret named name that outlives its SQLite row, such as a
// wallet recovery phrase that holds funds: the orphan sweep never deletes it, and the same
// name finds it again after its row is lost.
func KeptID(name string) string {
	sum := sha256.Sum256([]byte("kept-secret:" + name))
	return keptMarker + hex.EncodeToString(sum[:(32-len(keptMarker))/2])
}

// IsKeptID reports whether id is a KeptID.
func IsKeptID(id string) bool { return strings.HasPrefix(id, keptMarker) }

// ValidateID checks that id is strictly 32 lowercase hex characters (128-bit logical ID).
func ValidateID(id string) error {
	if len(id) != 32 {
		return ErrInvalidID
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ErrInvalidID
		}
	}
	return nil
}

// AccountKeyForDataDir derives the canonical Keychain account key:
// "dir:" + hex(SHA-256(filepath.EvalSymlinks(dataDir))).
func AccountKeyForDataDir(dataDir string) (string, error) {
	if dataDir == "" {
		return "", errors.New("secrets: empty data directory")
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// Resolve existing parent symlinks if the leaf directory has not been created yet.
		parentCanon, pErr := filepath.EvalSymlinks(filepath.Dir(absDir))
		if pErr != nil {
			return "", err
		}
		canonical = filepath.Join(parentCanon, filepath.Base(absDir))
	}
	sum := sha256.Sum256([]byte(canonical))
	return "dir:" + hex.EncodeToString(sum[:]), nil
}

// SecretStore provides per-logical-ID secret storage backed by the OS Keychain or a test double.
type SecretStore interface {
	Put(ctx context.Context, id string, value *Secret) error
	Get(ctx context.Context, id string) (*Secret, error)
	Delete(ctx context.Context, id string) error
	List(ctx context.Context) ([]string, error)
}
