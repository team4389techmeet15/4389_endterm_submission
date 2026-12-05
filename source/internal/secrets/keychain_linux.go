//go:build linux

package secrets

/*
#cgo linux pkg-config: libsecret-1
#include <stdlib.h>
#include "keychain_linux.h"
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

// DefaultKeychainService is the Secret Service attribute value for desktop secrets.
const DefaultKeychainService = "org.accesslayer.desktop.secrets"

type packedEnvelope struct {
	Version int               `json:"v"`
	Entries map[string]string `json:"entries"`
}

// LinuxSecretStore packs all logical secret IDs for a canonical data directory into
// one physical Secret Service item (libsecret) (DA-08).
type LinuxSecretStore struct {
	mu      sync.Mutex
	service string
	account string
}

// NewLinuxSecretStore creates a Secret Service (libsecret) adapter scoped to dataDir.
func NewLinuxSecretStore(dataDir string) (*LinuxSecretStore, error) {
	return NewLinuxSecretStoreWithService(DefaultKeychainService, dataDir)
}

// NewLinuxSecretStoreWithService creates a Keychain adapter with an explicit service name.
func NewLinuxSecretStoreWithService(service, dataDir string) (*LinuxSecretStore, error) {
	if service == "" {
		return nil, errors.New("secrets: empty keychain service")
	}
	account, err := AccountKeyForDataDir(dataDir)
	if err != nil {
		return nil, err
	}
	return &LinuxSecretStore{
		service: service,
		account: account,
	}, nil
}

// Account returns the derived "dir:<sha256>" Keychain account key.
func (k *LinuxSecretStore) Account() string {
	return k.account
}

func (k *LinuxSecretStore) Put(ctx context.Context, id string, value *Secret) error {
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

func (k *LinuxSecretStore) Get(ctx context.Context, id string) (*Secret, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateID(id); err != nil {
		return nil, err
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	env, err := k.readEnvelope()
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

func (k *LinuxSecretStore) Delete(ctx context.Context, id string) error {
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

func (k *LinuxSecretStore) List(ctx context.Context) ([]string, error) {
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
func (k *LinuxSecretStore) PurgePhysicalItem() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.deletePhysicalItem()
}

func (k *LinuxSecretStore) readEnvelope() (packedEnvelope, error) {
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
		return packedEnvelope{}, err
	}
	const maxKeychainBlobBytes = 16 * 1024 * 1024
	if outLen == 0 || outPtr == nil {
		return packedEnvelope{Version: 1, Entries: make(map[string]string)}, nil
	}
	if uint64(outLen) > maxKeychainBlobBytes {
		return packedEnvelope{}, fmt.Errorf("%w: keychain payload exceeds size limit", ErrUnavailable)
	}
	raw := C.GoBytes(unsafe.Pointer(outPtr), C.int(outLen))
	defer Wipe(raw)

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

func (k *LinuxSecretStore) writeEnvelope(env packedEnvelope) error {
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

func (k *LinuxSecretStore) deletePhysicalItem() error {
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
