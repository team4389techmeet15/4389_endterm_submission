//go:build darwin

package secrets

// NewPlatformStore creates the macOS file-based Keychain SecretStore for dataDir.
func NewPlatformStore(dataDir string) (SecretStore, error) {
	return NewDarwinKeychainStore(dataDir)
}
