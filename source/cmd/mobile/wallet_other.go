//go:build !darwin

package main

import "errors"

// keychainSlot has no Keychain off Apple platforms yet; the Android core adds the Keystore.
func keychainSlot(string, string) (slot, error) {
	return slot{}, errors.New("no keychain on this platform")
}
