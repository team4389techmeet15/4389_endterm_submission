//go:build !darwin && !linux

package secrets

// NewPlatformStore returns ErrUnavailable on unsupported platforms until a Windows adapter lands.
func NewPlatformStore(dataDir string) (SecretStore, error) {
	return nil, ErrUnavailable
}
