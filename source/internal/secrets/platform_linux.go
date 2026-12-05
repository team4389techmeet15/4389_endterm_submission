//go:build linux

package secrets

// NewPlatformStore creates the Secret Service (libsecret) SecretStore for dataDir.
func NewPlatformStore(dataDir string) (SecretStore, error) {
	return NewLinuxSecretStore(dataDir)
}
