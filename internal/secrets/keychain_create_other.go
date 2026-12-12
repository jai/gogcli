//go:build !darwin || !cgo

package secrets

import "github.com/99designs/keyring"

func withNativeKeychainCreate(ring keyring.Keyring, _ keyring.Keyring, _ string, _ bool) keyring.Keyring {
	return ring
}
