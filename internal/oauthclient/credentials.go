//nolint:wsl_v5
package oauthclient

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/99designs/keyring"

	"github.com/openclaw/gogcli/internal/config"
	"github.com/openclaw/gogcli/internal/filelock"
	"github.com/openclaw/gogcli/internal/secrets"
)

const clientSecretKeyFmt = "client/%s/client-secret"

var (
	errEmptyClientSecret       = errors.New("OAuth client secret in keyring is empty")
	errNilCredentialFiles      = errors.New("credential file store is nil")
	errNilSecretStore          = errors.New("secret store is nil")
	ErrCredentialsAlreadyExist = errors.New("OAuth client credentials already exist")
)

type CredentialsStore struct {
	files       *config.ClientCredentialsStore
	openSecrets func() (secrets.SecretStore, error)
}

func NewCredentialsStore(files *config.ClientCredentialsStore, secretStore secrets.SecretStore) (*CredentialsStore, error) {
	if secretStore == nil {
		return NewCredentialsStoreWithSecretStoreOpener(files, nil)
	}
	return NewCredentialsStoreWithSecretStoreOpener(files, func() (secrets.SecretStore, error) {
		return secretStore, nil
	})
}

// NewCredentialsStoreWithSecretStoreOpener defers keyring access until an operation needs it.
func NewCredentialsStoreWithSecretStoreOpener(files *config.ClientCredentialsStore, openSecrets func() (secrets.SecretStore, error)) (*CredentialsStore, error) {
	if files == nil {
		return nil, errNilCredentialFiles
	}
	if openSecrets == nil {
		return nil, errNilSecretStore
	}

	return &CredentialsStore{files: files, openSecrets: openSecrets}, nil
}

func ClientSecretKey(client string) (string, error) {
	normalized, err := config.NormalizeClientNameOrDefault(client)
	if err != nil {
		return "", fmt.Errorf("normalize client: %w", err)
	}
	return fmt.Sprintf(clientSecretKeyFmt, normalized), nil
}

func (s *CredentialsStore) PathFor(client string) (string, error) {
	path, err := s.files.PathFor(client)
	if err != nil {
		return "", fmt.Errorf("resolve credentials path: %w", err)
	}
	return path, nil
}

// withSlotLock creates the persistent sibling lock before changing either half
// of the credential pair. Keep the lock file even after deleting the pair.
func (s *CredentialsStore) withSlotLock(client string, use func(string) error) error {
	normalized, err := config.NormalizeClientNameOrDefault(client)
	if err != nil {
		return fmt.Errorf("normalize client: %w", err)
	}
	path, err := s.PathFor(normalized)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("prepare OAuth client metadata directory: %w", err)
	}
	if err := filelock.Shared(path+".lock", 0).WithExclusive(func() error {
		return use(normalized)
	}); err != nil {
		return fmt.Errorf("lock OAuth client credentials: %w", err)
	}
	return nil
}

func (s *CredentialsStore) withSlotRead(client string, read func(string) error) error {
	normalized, err := config.NormalizeClientNameOrDefault(client)
	if err != nil {
		return fmt.Errorf("normalize client: %w", err)
	}
	path, err := s.PathFor(normalized)
	if err != nil {
		return err
	}
	lock := filelock.Shared(path+".lock", 0)
	readSlot := func() error { return read(normalized) }
	if ran, lockErr := lock.WithExistingShared(readSlot); ran || lockErr != nil {
		if lockErr != nil {
			return fmt.Errorf("read OAuth client credential slot: %w", lockErr)
		}
		return nil
	}

	// A legacy slot may have no lock, and its directory may be read-only.
	// If a writer appeared during the unlocked read, repeat it under the lock.
	readErr := readSlot()
	if ran, lockErr := lock.WithExistingShared(readSlot); ran || lockErr != nil {
		if lockErr != nil {
			return fmt.Errorf("read OAuth client credential slot: %w", lockErr)
		}
		return nil
	}
	return readErr
}

func (s *CredentialsStore) secretStore() (secrets.SecretStore, error) {
	store, err := s.openSecrets()
	if err != nil {
		return nil, fmt.Errorf("open OAuth credential secret store: %w", err)
	}
	if store == nil {
		return nil, errNilSecretStore
	}
	return store, nil
}

func (s *CredentialsStore) Write(client string, creds config.ClientCredentials, insecure bool) error {
	return s.withSlotLock(client, func(normalized string) error {
		return s.writeLocked(normalized, creds, insecure)
	})
}

func (s *CredentialsStore) writeLocked(client string, creds config.ClientCredentials, insecure bool) error {
	store, err := s.secretStore()
	if err != nil {
		return err
	}
	key := fmt.Sprintf(clientSecretKeyFmt, client)
	if insecure {
		if writeErr := s.files.Write(client, creds); writeErr != nil {
			return fmt.Errorf("write legacy credentials: %w", writeErr)
		}
		if deleteErr := store.DeleteSecret(key); deleteErr != nil && !errors.Is(deleteErr, keyring.ErrKeyNotFound) {
			return fmt.Errorf("delete OAuth client secret from keyring: %w", deleteErr)
		}
		return nil
	}
	if err := store.SetSecret(key, []byte(strings.TrimSpace(creds.ClientSecret))); err != nil {
		return fmt.Errorf("store OAuth client secret: %w", err)
	}
	return s.writeMetadata(client, creds)
}

func (s *CredentialsStore) writeMetadata(client string, creds config.ClientCredentials) error {
	if writeErr := s.files.WriteMetadata(client, creds); writeErr != nil {
		return fmt.Errorf("write credentials metadata: %w", writeErr)
	}
	return nil
}

func (s *CredentialsStore) Read(client string) (config.ClientCredentials, error) {
	var creds config.ClientCredentials
	err := s.withSlotRead(client, func(normalized string) error {
		var readErr error
		creds, readErr = s.readLocked(normalized)
		return readErr
	})
	if err != nil {
		return config.ClientCredentials{}, err
	}
	return creds, nil
}

func (s *CredentialsStore) readLocked(client string) (config.ClientCredentials, error) {
	creds, err := s.files.ReadMetadata(client)
	if err != nil {
		return config.ClientCredentials{}, fmt.Errorf("read credentials metadata: %w", err)
	}
	if strings.TrimSpace(creds.ClientSecret) != "" {
		return creds, nil
	}
	store, err := s.secretStore()
	if err != nil {
		return config.ClientCredentials{}, err
	}
	secret, err := store.GetSecret(fmt.Sprintf(clientSecretKeyFmt, client))
	if err != nil {
		return config.ClientCredentials{}, fmt.Errorf("read OAuth client secret from keyring: %w", err)
	}
	creds.ClientSecret = strings.TrimSpace(string(secret))
	if creds.ClientSecret == "" {
		return config.ClientCredentials{}, errEmptyClientSecret
	}
	return creds, nil
}

func (s *CredentialsStore) Delete(client string) error {
	return s.withSlotLock(client, s.deleteLocked)
}

func (s *CredentialsStore) deleteLocked(client string) error {
	store, err := s.secretStore()
	if err != nil {
		return err
	}

	creds, readErr := s.files.ReadMetadata(client)
	hasPlaintextSecret := readErr == nil && strings.TrimSpace(creds.ClientSecret) != ""
	secretErr := store.DeleteSecret(fmt.Sprintf(clientSecretKeyFmt, client))
	if secretErr != nil {
		if !errors.Is(secretErr, keyring.ErrKeyNotFound) && !hasPlaintextSecret {
			return fmt.Errorf("delete OAuth client secret: %w", secretErr)
		}
	}

	fileErr := s.files.Delete(client)
	if fileErr != nil {
		return fmt.Errorf("delete credentials metadata: %w", fileErr)
	}
	return nil
}

func (s *CredentialsStore) ClientSecretInKeyring(client string) bool {
	var exists bool
	err := s.withSlotRead(client, func(normalized string) error {
		store, err := s.secretStore()
		if err != nil {
			return err
		}
		secret, err := store.GetSecret(fmt.Sprintf(clientSecretKeyFmt, normalized))
		exists = err == nil && strings.TrimSpace(string(secret)) != ""
		if err != nil {
			return fmt.Errorf("inspect OAuth client secret: %w", err)
		}
		return nil
	})
	return err == nil && exists
}
