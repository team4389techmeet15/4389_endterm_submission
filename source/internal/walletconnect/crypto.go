package walletconnect

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// The WalletConnect v2 cryptography: a topic is the SHA-256 of its 32-byte symmetric key,
// a session key is HKDF-SHA256 of an X25519 shared secret, and every message is a type 0
// envelope: 0x00, a 12-byte nonce and the ChaCha20-Poly1305 sealed JSON, in base64.

const (
	keySize       = 32
	envelopeType0 = 0x00
)

var errEnvelope = errors.New("walletconnect: message could not be opened")

// newSymKey returns a random 32-byte key.
func newSymKey() ([]byte, error) {
	k := make([]byte, keySize)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return k, nil
}

// topicOf is the topic of a symmetric key.
func topicOf(symKey []byte) string {
	h := sha256.Sum256(symKey)
	return hex.EncodeToString(h[:])
}

// sessionKey derives the session's symmetric key from our X25519 key and the wallet's
// public key.
func sessionKey(self *ecdh.PrivateKey, peerPublicHex string) ([]byte, error) {
	raw, err := hex.DecodeString(peerPublicHex)
	if err != nil || len(raw) != keySize {
		return nil, errors.New("walletconnect: bad wallet public key")
	}
	peer, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return nil, err
	}
	shared, err := self.ECDH(peer)
	if err != nil {
		return nil, err
	}
	return hkdf.Key(sha256.New, shared, nil, "", keySize)
}

// seal encrypts plaintext into a type 0 envelope.
func seal(symKey, plaintext []byte) (string, error) {
	aead, err := chacha20poly1305.New(symKey)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, chacha20poly1305.NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+aead.Overhead())
	out = append(out, envelopeType0)
	out = append(out, nonce...)
	out = aead.Seal(out, nonce, plaintext, nil)
	return base64.StdEncoding.EncodeToString(out), nil
}

// open decrypts a type 0 envelope. Other envelope types are refused: a dapp never needs
// type 1, which carries a sender key for authentication requests.
func open(symKey []byte, message string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(message)
	if err != nil || len(raw) < 1+chacha20poly1305.NonceSize || raw[0] != envelopeType0 {
		return nil, errEnvelope
	}
	aead, err := chacha20poly1305.New(symKey)
	if err != nil {
		return nil, err
	}
	nonce := raw[1 : 1+chacha20poly1305.NonceSize]
	pt, err := aead.Open(nil, nonce, raw[1+chacha20poly1305.NonceSize:], nil)
	if err != nil {
		return nil, errEnvelope
	}
	return pt, nil
}

// relayAudience is the aud claim of the relay token.
const relayAudience = "wss://relay.walletconnect.org"

// relayToken signs the relay's client token: an EdDSA JWT whose issuer is the did:key of
// a client key made for this process, so the relay cannot link runs of the app.
func relayToken(key ed25519.PrivateKey, now time.Time) (string, error) {
	sub := make([]byte, 32)
	if _, err := rand.Read(sub); err != nil {
		return "", err
	}
	header, _ := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT"})
	claims, err := json.Marshal(map[string]any{
		"iss": didKey(key.Public().(ed25519.PublicKey)),
		"sub": hex.EncodeToString(sub),
		"aud": relayAudience,
		"iat": now.Unix(),
		"exp": now.Add(24 * time.Hour).Unix(),
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sig := ed25519.Sign(key, []byte(signing))
	return signing + "." + enc.EncodeToString(sig), nil
}

// didKey is the did:key of an Ed25519 public key: "did:key:z" and the base58btc of the
// multicodec prefix 0xed 0x01 and the key.
func didKey(pub ed25519.PublicKey) string {
	return "did:key:z" + base58(append([]byte{0xed, 0x01}, pub...))
}

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func base58(b []byte) string {
	n := new(big.Int).SetBytes(b)
	radix, mod := big.NewInt(58), new(big.Int)
	var out []byte
	for n.Sign() > 0 {
		n.DivMod(n, radix, mod)
		out = append(out, base58Alphabet[mod.Int64()])
	}
	for _, c := range b {
		if c != 0 {
			break
		}
		out = append(out, base58Alphabet[0])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

// payloadID is a JSON-RPC ID in the WalletConnect form: the time in milliseconds times
// 1000 plus three random digits.
func payloadID(now time.Time) uint64 {
	var r [2]byte
	_, _ = rand.Read(r[:])
	return uint64(now.UnixMilli())*1000 + uint64(int(r[0])<<8|int(r[1]))%1000
}
