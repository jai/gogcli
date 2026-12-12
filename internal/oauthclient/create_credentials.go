package oauthclient

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/openclaw/gogcli/internal/config"
	"github.com/openclaw/gogcli/internal/secrets"
)

var errMetadataNotDirectory = errors.New("OAuth client metadata parent is not a directory")

// Create saves a credential pair only if both metadata and secret are absent.
func (s *CredentialsStore) Create(client string, creds config.ClientCredentials) error {
	return s.withSlotLock(client, func(normalized string) error {
		paths, err := s.files.MetadataPathsFor(normalized)
		if err != nil {
			return fmt.Errorf("resolve OAuth client metadata: %w", err)
		}

		if metadataErr := checkUnoccupiedMetadata(paths); metadataErr != nil {
			return metadataErr
		}

		store, err := s.secretStore()
		if err != nil {
			return err
		}
		key := fmt.Sprintf(clientSecretKeyFmt, normalized)

		createErr := secrets.CreateSecret(store, key, []byte(strings.TrimSpace(creds.ClientSecret)))
		if errors.Is(createErr, secrets.ErrSecretAlreadyExists) {
			return fmt.Errorf("%w: %w", ErrCredentialsAlreadyExist, createErr)
		}

		if createErr != nil {
			return fmt.Errorf("create OAuth client secret: %w", createErr)
		}

		return s.writeMetadata(normalized, creds)
	})
}

func checkUnoccupiedMetadata(paths []string) error {
	for _, path := range paths {
		// Any entry occupies the slot, including malformed files and dangling symlinks.
		_, err := os.Lstat(path)
		if err == nil {
			return ErrCredentialsAlreadyExist
		}

		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect OAuth client metadata: %w", err)
		}

		// A path lookup can report a missing entry when its parent is a file.
		dir := filepath.Dir(path)

		info, err := os.Stat(dir)
		if err == nil && !info.IsDir() {
			return fmt.Errorf("inspect OAuth client metadata %q: %w", dir, errMetadataNotDirectory)
		}

		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect OAuth client metadata directory: %w", err)
		}
	}

	return nil
}
