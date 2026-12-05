// Package session manages Keychain-protected ECDSA session delegate keys
// (DA-08), persisted nonce allocation, and strict EIP-1559 signing and
// fresh-circuit broadcast for MetaMask Delegation Framework v1.3.0 redemptions.
package session

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"

	"accesslayer/internal/core"
	"accesslayer/internal/secrets"
	"github.com/ethereum/go-ethereum/crypto"
)

const rawPrivateKeyBytes = 32

var (
	// ErrStoreUnavailable indicates no SecretStore was configured.
	ErrStoreUnavailable = errors.New("session: secret store unavailable")
	// ErrKeyExists indicates a session delegate key already exists for (chainID, owner).
	ErrKeyExists = errors.New("session: delegate key already exists")
	// ErrKeyNotFound indicates no session delegate key is stored for (chainID, owner).
	ErrKeyNotFound = errors.New("session: delegate key not found")
	// ErrCorruptKey indicates stored key material failed ECDSA private key validation.
	ErrCorruptKey = errors.New("session: stored delegate key is corrupt")
)

// SessionSecretScope returns the canonical human-readable scope identifier
// for a session delegate key before 128-bit logical ID hashing:
// "session-delegate:<chainID>:<owner.LowerHex()>".
func SessionSecretScope(chainID core.ChainID, owner core.Address) string {
	return "session-delegate:" + strconv.FormatUint(uint64(chainID), 10) + ":" + owner.LowerHex()
}

// SessionSecretRef derives the deterministic 128-bit lowercase hex logical
// SecretStore ID (DA-08) for the session delegate key of (chainID, owner).
// It hashes SessionSecretScope with SHA-256 and truncates to 16 bytes (32 hex
// characters) so it satisfies secrets.ValidateID and never exposes addresses as
// plaintext keys inside the Keychain envelope.
func SessionSecretRef(chainID core.ChainID, owner core.Address) string {
	sum := sha256.Sum256([]byte(SessionSecretScope(chainID, owner)))
	return hex.EncodeToString(sum[:16])
}

// KeyManager stores and accesses ECDSA session delegate private keys strictly
// through secrets.SecretStore (DA-08). Raw private keys are never persisted to
// JSON files, never logged, and always wiped from memory immediately after use.
type KeyManager struct {
	store secrets.SecretStore
}

// NewKeyManager constructs a KeyManager backed by store.
func NewKeyManager(store secrets.SecretStore) (*KeyManager, error) {
	if store == nil {
		return nil, ErrStoreUnavailable
	}
	return &KeyManager{store: store}, nil
}

// Create generates a new secp256k1 ECDSA session delegate key for (chainID, owner),
// stores its 32-byte raw scalar in SecretStore under SessionSecretRef(chainID, owner),
// wipes all temporary key bytes, and returns the delegate's Ethereum address.
func (m *KeyManager) Create(ctx context.Context, chainID core.ChainID, owner core.Address) (core.Address, error) {
	return m.CreateWithRef(ctx, chainID, owner, "")
}

// CreateWithRef is like Create but stores under an explicit 32-hex secretRef
// when non-empty (defaulting to SessionSecretRef(chainID, owner)).
func (m *KeyManager) CreateWithRef(ctx context.Context, chainID core.ChainID, owner core.Address, secretRef string) (core.Address, error) {
	ref, err := resolveRef(chainID, owner, secretRef)
	if err != nil {
		return core.Address{}, err
	}
	if m == nil || m.store == nil {
		return core.Address{}, ErrStoreUnavailable
	}

	existing, err := m.store.Get(ctx, ref)
	if err == nil {
		existing.Zero()
		return core.Address{}, ErrKeyExists
	}
	if !errors.Is(err, secrets.ErrNotFound) {
		return core.Address{}, err
	}

	priv, err := crypto.GenerateKey()
	if err != nil {
		return core.Address{}, fmt.Errorf("session: generate key: %w", err)
	}
	defer zeroPrivateKey(priv)

	addr := core.Address(crypto.PubkeyToAddress(priv.PublicKey))
	raw := make([]byte, rawPrivateKeyBytes)
	priv.D.FillBytes(raw)
	sec := secrets.Take(raw) // copies raw and zeroes raw immediately
	defer sec.Zero()

	if err := m.store.Put(ctx, ref, sec); err != nil {
		return core.Address{}, err
	}
	return addr, nil
}

// CreateOrLoad loads an existing delegate key address for (chainID, owner) or
// creates a new one if absent. The second return value is true when created.
func (m *KeyManager) CreateOrLoad(ctx context.Context, chainID core.ChainID, owner core.Address) (core.Address, bool, error) {
	addr, err := m.Address(ctx, chainID, owner)
	if err == nil {
		return addr, false, nil
	}
	if !errors.Is(err, ErrKeyNotFound) {
		return core.Address{}, false, err
	}
	addr, err = m.Create(ctx, chainID, owner)
	if err != nil {
		return core.Address{}, false, err
	}
	return addr, true, nil
}

// Address loads the stored delegate key for (chainID, owner), derives its
// Ethereum address, wipes raw key bytes immediately, and returns the address.
func (m *KeyManager) Address(ctx context.Context, chainID core.ChainID, owner core.Address) (core.Address, error) {
	return m.AddressWithRef(ctx, chainID, owner, "")
}

// AddressWithRef is like Address with an optional explicit secretRef.
func (m *KeyManager) AddressWithRef(ctx context.Context, chainID core.ChainID, owner core.Address, secretRef string) (core.Address, error) {
	var addr core.Address
	err := m.withPrivateKey(ctx, chainID, owner, secretRef, func(a core.Address, _ *ecdsa.PrivateKey) error {
		addr = a
		return nil
	})
	if err != nil {
		return core.Address{}, err
	}
	return addr, nil
}

// Exists reports whether a delegate key is stored for (chainID, owner).
func (m *KeyManager) Exists(ctx context.Context, chainID core.ChainID, owner core.Address) (bool, error) {
	_, err := m.Address(ctx, chainID, owner)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrKeyNotFound) {
		return false, nil
	}
	return false, err
}

// Delete removes the stored session delegate key for (chainID, owner) from SecretStore.
func (m *KeyManager) Delete(ctx context.Context, chainID core.ChainID, owner core.Address) error {
	return m.DeleteWithRef(ctx, chainID, owner, "")
}

// DeleteWithRef removes the session delegate key stored under secretRef (or
// SessionSecretRef(chainID, owner) when empty).
func (m *KeyManager) DeleteWithRef(ctx context.Context, chainID core.ChainID, owner core.Address, secretRef string) error {
	ref, err := resolveRef(chainID, owner, secretRef)
	if err != nil {
		return err
	}
	if m == nil || m.store == nil {
		return ErrStoreUnavailable
	}
	return m.store.Delete(ctx, ref)
}

// withPrivateKey loads the secret bytes from SecretStore, constructs an ECDSA
// private key, invokes fn, and unconditionally zeroes both the raw byte slice
// and the ECDSA scalar before returning.
func (m *KeyManager) withPrivateKey(
	ctx context.Context,
	chainID core.ChainID,
	owner core.Address,
	secretRef string,
	fn func(addr core.Address, priv *ecdsa.PrivateKey) error,
) error {
	if m == nil || m.store == nil {
		return ErrStoreUnavailable
	}
	ref, err := resolveRef(chainID, owner, secretRef)
	if err != nil {
		return err
	}
	sec, err := m.store.Get(ctx, ref)
	if err != nil {
		if errors.Is(err, secrets.ErrNotFound) {
			return ErrKeyNotFound
		}
		return err
	}
	defer sec.Zero()

	raw := sec.Bytes()
	defer clear(raw)

	priv, err := parsePrivateKeyBytes(raw)
	if err != nil {
		return err
	}
	defer zeroPrivateKey(priv)

	addr := core.Address(crypto.PubkeyToAddress(priv.PublicKey))
	return fn(addr, priv)
}

func parsePrivateKeyBytes(raw []byte) (*ecdsa.PrivateKey, error) {
	if len(raw) != rawPrivateKeyBytes {
		return nil, ErrCorruptKey
	}
	priv, err := crypto.ToECDSA(raw)
	if err != nil || priv == nil || priv.D == nil || priv.D.Sign() <= 0 {
		return nil, ErrCorruptKey
	}
	return priv, nil
}

func zeroPrivateKey(priv *ecdsa.PrivateKey) {
	if priv == nil {
		return
	}
	zeroBigInt(priv.D)
	priv.D = nil
}

func zeroBigInt(v *big.Int) {
	if v == nil {
		return
	}
	words := v.Bits()
	clear(words)
	v.SetInt64(0)
}

func resolveRef(chainID core.ChainID, owner core.Address, secretRef string) (string, error) {
	if err := chainID.Validate(); err != nil {
		return "", err
	}
	if owner.IsZero() {
		return "", fmt.Errorf("%w: zero owner address", ErrInvalidRequest)
	}
	if secretRef != "" {
		if err := secrets.ValidateID(secretRef); err != nil {
			return "", err
		}
		return secretRef, nil
	}
	return SessionSecretRef(chainID, owner), nil
}
