package goliteparse

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
)

// The latin subset of ocria-nano 1.0.0 (detector, script router, latin recognizer), packed
// by scripts/fetch-models.sh from the files LiteParse 2.21.2 pins. The module checks every
// file against the same pins again when it loads the bundle.
//
//go:embed models/ocria-nano-latin.bin
var modelsBundle []byte

//go:embed models/ocria-nano-latin.bin.sha256
var modelsSHA256 string

// ModelsBundle returns the embedded OCR models for Options.Models, after checking their
// pinned hash.
func ModelsBundle() ([]byte, error) {
	sum := sha256.Sum256(modelsBundle)
	if hex.EncodeToString(sum[:]) != string(bytes.TrimSpace([]byte(modelsSHA256))) {
		return nil, fmt.Errorf("%w: embedded models hash mismatch", ErrModule)
	}
	return modelsBundle, nil
}
