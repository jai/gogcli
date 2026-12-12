package secrets

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/99designs/keyring"
)

var (
	ErrSecretAlreadyExists     = errors.New("secret already exists")
	ErrSecretCreateUnsupported = errors.New("keyring backend does not support create-only secret writes")
)

// CreateSecret stores a secret only if the key is unused. A store that lacks
// an atomic create operation must reject the request.
func CreateSecret(store SecretStore, key string, value []byte) error {
	creator, ok := store.(interface{ CreateSecret(string, []byte) error })
	if !ok {
		return ErrSecretCreateUnsupported
	}

	if err := creator.CreateSecret(key, value); err != nil {
		return fmt.Errorf("create secret: %w", err)
	}

	return nil
}

func (s *KeyringStore) CreateSecret(key string, value []byte) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return errMissingSecretKey
	}

	if ring, ok := s.ring.(*fileSafeKeyring); ok {
		if ring.dir == "" || !isFileKeyring(ring.inner) || s.lock == nil || s.lock.mu == nil || s.lock.path != filepath.Join(ring.dir, keyringLockFilename) {
			return ErrSecretCreateUnsupported
		}

		return s.withWriteLock(func() error {
			return ring.createSecretLocked(key, value)
		})
	}

	creator, ok := s.ring.(interface{ Create(keyring.Item) error })
	if !ok {
		return ErrSecretCreateUnsupported
	}

	if err := s.withWriteLock(func() error {
		return creator.Create(keyringItem(key, value))
	}); err != nil {
		return wrapKeychainError(fmt.Errorf("create secret: %w", err))
	}

	return nil
}
