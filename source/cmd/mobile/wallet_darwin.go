package main

import "accesslayer/internal/secrets"

// keychainSlot is the one item of a Keychain service of its own.
func keychainSlot(dataDir, service string) (slot, error) {
	st, err := secrets.NewDarwinKeychainStoreWithService(service, dataDir)
	if err != nil {
		return slot{}, err
	}
	return slot{st: st}, nil
}
