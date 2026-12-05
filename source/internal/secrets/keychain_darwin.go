//go:build darwin

package secrets

/*
#cgo darwin CFLAGS: -fobjc-arc
#cgo darwin LDFLAGS: -framework Security -framework Foundation
#include <stdlib.h>
#include "keychain_darwin.h"
*/
import "C"

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"unsafe"
)

// DefaultKeychainService is the macOS generic-password service name for desktop secrets.
const DefaultKeychainService = "org.accesslayer.desktop.secrets"

type packedEnvelope struct {
	Version int               `json:"v"`
	Entries map[string]string `json:"entries"`
}

// DarwinKeychainStore packs all logical secret IDs for a canonical data directory into
// one physical file-based Keychain generic-password item (DA-08).
type DarwinKeychainStore struct {
	mu      sync.Mutex // serializes every access to the physical item
	service string
	account string
	read    func() ([]byte, error) // stands in for the native read in tests; nil in production

	flightMu sync.Mutex
	flight   *itemRead // the read that Get calls share while it runs
}

// itemRead is one read of the physical item that Get calls share. The read and each Get
// waiting on it hold a reference; the last to let go wipes the bytes, so a read that every
// caller abandoned wipes its copy when it finishes.
type itemRead struct {
	done chan struct{} // closed once raw and err are set
	raw  []byte
	err  error
	refs int // guarded by DarwinKeychainStore.flightMu
}

// NewDarwinKeychainStore creates a file-based Keychain adapter scoped to dataDir.
func NewDarwinKeychainStore(dataDir string) (*DarwinKeychainStore, error) {
	return NewDarwinKeychainStoreWithService(DefaultKeychainService, dataDir)
}

// NewDarwinKeychainStoreWithService creates a Keychain adapter with an explicit service name.
func NewDarwinKeychainStoreWithService(service, dataDir string) (*DarwinKeychainStore, error) {
	if service == "" {
		return nil, errors.New("secrets: empty keychain service")
	}
	account, err := AccountKeyForDataDir(dataDir)
	if err != nil {
		return nil, err
	}
	return &DarwinKeychainStore{
		service: service,
		account: account,
	}, nil
}

// NewDarwinKeychainStoreWithRead is NewDarwinKeychainStoreWithService with read in place of
// the native read of the physical item; the store wipes the bytes read returns. Writes and
// deletes still use the macOS Keychain. Tests use it to stand in for a read that waits on a
// macOS prompt.
func NewDarwinKeychainStoreWithRead(service, dataDir string, read func() ([]byte, error)) (*DarwinKeychainStore, error) {
	k, err := NewDarwinKeychainStoreWithService(service, dataDir)
	if err != nil {
		return nil, err
	}
	k.read = read
	return k, nil
}

// Account returns the derived "dir:<sha256>" Keychain account key.
func (k *DarwinKeychainStore) Account() string {
	return k.account
}

func (k *DarwinKeychainStore) Put(ctx context.Context, id string, value *Secret) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateID(id); err != nil {
		return err
	}
	if value == nil {
		return errors.New("secrets: nil secret")
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	env, err := k.readEnvelope()
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		env = packedEnvelope{Version: 1, Entries: make(map[string]string)}
	}
	raw := value.Bytes()
	defer Wipe(raw)
	env.Entries[id] = base64.StdEncoding.EncodeToString(raw)
	return k.writeEnvelope(env)
}

func (k *DarwinKeychainStore) Get(ctx context.Context, id string) (*Secret, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateID(id); err != nil {
		return nil, err
	}

	// The native read can wait on a macOS prompt and cannot be interrupted. It runs on
	// its own goroutine so that Get stops waiting when ctx ends, for example on Stop.
	r := k.joinRead()
	defer k.releaseRead(r)
	select {
	case <-r.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if r.err != nil {
		return nil, r.err
	}
	env, err := parseEnvelope(r.raw)
	if err != nil {
		return nil, err
	}
	enc, ok := env.Entries[id]
	if !ok {
		return nil, ErrNotFound
	}
	decoded, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, fmt.Errorf("%w: corrupt secret entry", ErrUnavailable)
	}
	return Take(decoded), nil
}

func (k *DarwinKeychainStore) Delete(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateID(id); err != nil {
		return err
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	env, err := k.readEnvelope()
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if _, exists := env.Entries[id]; !exists {
		return nil
	}
	delete(env.Entries, id)
	if len(env.Entries) == 0 {
		return k.deletePhysicalItem()
	}
	return k.writeEnvelope(env)
}

func (k *DarwinKeychainStore) List(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	env, err := k.readEnvelope()
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	ids := make([]string, 0, len(env.Entries))
	for id := range env.Entries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

// PurgePhysicalItem deletes the entire physical Keychain item for this directory.
func (k *DarwinKeychainStore) PurgePhysicalItem() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.deletePhysicalItem()
}

// joinRead returns the read in flight, or starts one. A Get that comes while an abandoned
// read still waits on its prompt joins it rather than queueing a second read and prompt.
func (k *DarwinKeychainStore) joinRead() *itemRead {
	k.flightMu.Lock()
	defer k.flightMu.Unlock()
	if k.flight == nil {
		k.flight = &itemRead{done: make(chan struct{}), refs: 1}
		go k.runRead(k.flight)
	}
	k.flight.refs++
	return k.flight
}

func (k *DarwinKeychainStore) runRead(r *itemRead) {
	k.mu.Lock()
	defer k.mu.Unlock()
	raw, err := k.readBlob()
	// The read leaves flight before it unlocks mu, so a Get after any later write reads again.
	k.flightMu.Lock()
	k.flight = nil
	r.raw, r.err = raw, err
	k.flightMu.Unlock()
	close(r.done)
	k.releaseRead(r)
}

func (k *DarwinKeychainStore) releaseRead(r *itemRead) {
	k.flightMu.Lock()
	r.refs--
	last := r.refs == 0
	k.flightMu.Unlock()
	if last {
		Wipe(r.raw)
	}
}

func (k *DarwinKeychainStore) readEnvelope() (packedEnvelope, error) {
	raw, err := k.readBlob()
	if err != nil {
		return packedEnvelope{}, err
	}
	defer Wipe(raw)
	return parseEnvelope(raw)
}

// readBlob returns a copy of the physical item's bytes, or nil for an empty item. The caller
// wipes the copy. The native read can wait on a macOS prompt until the user answers it.
func (k *DarwinKeychainStore) readBlob() ([]byte, error) {
	if k.read != nil {
		return k.read()
	}
	cService := C.CString(k.service)
	cAccount := C.CString(k.account)
	defer func() {
		C.free(unsafe.Pointer(cService))
		C.free(unsafe.Pointer(cAccount))
	}()

	var outPtr *C.uchar
	var outLen C.size_t
	var osStatus C.int32_t
	rc := C.al_kc_read_blob(cService, cAccount, &outPtr, &outLen, &osStatus)
	if outPtr != nil {
		defer C.al_kc_wipe_and_free(outPtr, outLen)
	}
	if err := mapKCStatus(rc, int32(osStatus)); err != nil {
		return nil, err
	}
	const maxKeychainBlobBytes = 16 * 1024 * 1024
	if outLen == 0 || outPtr == nil {
		return nil, nil
	}
	if uint64(outLen) > maxKeychainBlobBytes {
		return nil, fmt.Errorf("%w: keychain payload exceeds size limit", ErrUnavailable)
	}
	return C.GoBytes(unsafe.Pointer(outPtr), C.int(outLen)), nil
}

// parseEnvelope decodes the physical item's bytes. Empty bytes are an empty envelope.
func parseEnvelope(raw []byte) (packedEnvelope, error) {
	if len(raw) == 0 {
		return packedEnvelope{Version: 1, Entries: make(map[string]string)}, nil
	}
	var env packedEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return packedEnvelope{}, fmt.Errorf("%w: corrupt keychain payload", ErrUnavailable)
	}
	if env.Version != 1 {
		return packedEnvelope{}, fmt.Errorf("%w: unsupported keychain payload version %d", ErrUnavailable, env.Version)
	}
	if env.Entries == nil {
		env.Entries = make(map[string]string)
	}
	return env, nil
}

func (k *DarwinKeychainStore) writeEnvelope(env packedEnvelope) error {
	env.Version = 1
	raw, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("%w: encode payload", ErrUnavailable)
	}
	defer Wipe(raw)

	cService := C.CString(k.service)
	cAccount := C.CString(k.account)
	cBuf := C.CBytes(raw)
	defer func() {
		C.free(unsafe.Pointer(cService))
		C.free(unsafe.Pointer(cAccount))
		C.al_kc_wipe_and_free((*C.uchar)(cBuf), C.size_t(len(raw)))
	}()

	var osStatus C.int32_t
	rc := C.al_kc_write_blob(cService, cAccount, (*C.uchar)(cBuf), C.size_t(len(raw)), &osStatus)
	return mapKCStatus(rc, int32(osStatus))
}

func (k *DarwinKeychainStore) deletePhysicalItem() error {
	cService := C.CString(k.service)
	cAccount := C.CString(k.account)
	defer func() {
		C.free(unsafe.Pointer(cService))
		C.free(unsafe.Pointer(cAccount))
	}()

	var osStatus C.int32_t
	rc := C.al_kc_delete_blob(cService, cAccount, &osStatus)
	return mapKCStatus(rc, int32(osStatus))
}

func mapKCStatus(rc C.int, osStatus int32) error {
	switch rc {
	case C.AL_KC_OK:
		return nil
	case C.AL_KC_NOT_FOUND:
		return ErrNotFound
	case C.AL_KC_LOCKED:
		return fmt.Errorf("%w (status=%d)", ErrLocked, osStatus)
	case C.AL_KC_USER_DENIED:
		return fmt.Errorf("%w (status=%d)", ErrUserDenied, osStatus)
	default:
		return fmt.Errorf("%w (status=%d)", ErrUnavailable, osStatus)
	}
}
