package secrets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/99designs/keyring"
	"github.com/mtibben/percent"

	"github.com/openclaw/gogcli/internal/config"
)

const fileCreateTestKey = "client/personal/client-secret"

func openFileCreateTestStore(t *testing.T, layout config.Layout) *KeyringStore {
	t.Helper()

	store, err := Open(OpenOptions{Layout: layout, Backend: "file", Password: "synthetic-password", PasswordSet: true, GOOS: runtime.GOOS})
	if err != nil {
		t.Fatal(err)
	}

	return store.(*KeyringStore)
}

func TestCreateSecretFileBackendSharedDirectory(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	first := openFileCreateTestStore(t, config.Layout{ConfigDir: t.TempDir(), DataDir: dataDir})

	second := openFileCreateTestStore(t, config.Layout{ConfigDir: t.TempDir(), DataDir: dataDir})
	if first.lock == nil || second.lock == nil || first.lock.mu != second.lock.mu || first.lock.path != second.lock.path {
		t.Fatal("stores with separate config homes must share the backend-directory lock")
	}

	type attempt struct {
		value string
		err   error
	}
	start := make(chan struct{})
	results := make(chan attempt, 2)
	values := []string{"synthetic-first", "synthetic-second"}

	for i, store := range []*KeyringStore{first, second} {
		go func() {
			<-start

			value := values[i]
			results <- attempt{value: value, err: CreateSecret(store, fileCreateTestKey, []byte(value))}
		}()
	}

	close(start)

	var winner string
	duplicates := 0

	for range 2 {
		result := <-results
		switch {
		case result.err == nil:
			winner = result.value
		case errors.Is(result.err, ErrSecretAlreadyExists):
			duplicates++
		default:
			t.Errorf("create: %v", result.err)
		}
	}

	if winner == "" || duplicates != 1 {
		t.Fatalf("winner = %q, duplicates = %d, want one of each", winner, duplicates)
	}

	for _, store := range []*KeyringStore{first, second} {
		if secret, err := store.GetSecret(fileCreateTestKey); err != nil || string(secret) != winner {
			t.Fatalf("stored secret = %q, %v, want %q", secret, err, winner)
		}
	}
}

func TestCreateSecretFileBackendRejectsExistingEntries(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		legacy  bool
		corrupt bool
	}{
		{name: "encoded"},
		{name: "legacy", legacy: true},
		{name: "corrupt encoded", corrupt: true},
		{name: "corrupt legacy", legacy: true, corrupt: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			layout := config.Layout{ConfigDir: t.TempDir(), DataDir: t.TempDir()}
			store := openFileCreateTestStore(t, layout)
			ring := store.ring.(*fileSafeKeyring)

			backendKey := fileSafeKey(fileCreateTestKey)
			if tt.legacy {
				backendKey = fileCreateTestKey
			}

			path := filepath.Join(ring.dir, percent.Encode(backendKey, "/"))
			if tt.corrupt {
				if err := os.WriteFile(path, []byte("invalid encrypted payload"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := ring.inner.Set(keyringItem(backendKey, []byte("synthetic-existing"))); err != nil {
				t.Fatal(err)
			}

			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			result := CreateSecret(store, fileCreateTestKey, []byte("synthetic-new"))
			if tt.corrupt {
				if result == nil || !strings.Contains(result.Error(), "read existing file keyring item") || errors.Is(result, ErrSecretAlreadyExists) {
					t.Errorf("create = %v, want existing item read error", result)
				}
			} else if !errors.Is(result, ErrSecretAlreadyExists) {
				t.Errorf("create = %v, want duplicate", result)
			}

			if current, readErr := os.ReadFile(path); readErr != nil || string(current) != string(original) {
				t.Errorf("existing ciphertext changed: %v", readErr)
			}

			if tt.legacy {
				encoded := filepath.Join(ring.dir, fileSafeKey(fileCreateTestKey))
				if _, statErr := os.Lstat(encoded); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("rejected legacy collision created an encoded item: %v", statErr)
				}
			}
		})
	}
}

func TestCreateSecretFileBackendDeniesUnreadableItem(t *testing.T) {
	t.Parallel()

	layout := config.Layout{ConfigDir: t.TempDir(), DataDir: t.TempDir()}

	store := openFileCreateTestStore(t, layout)
	if err := store.SetSecret(fileCreateTestKey, []byte("synthetic-existing")); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(layout.KeyringDir(), fileSafeKey(fileCreateTestKey))
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })

	if _, err := os.ReadFile(path); !errors.Is(err, os.ErrPermission) {
		t.Skip("filesystem or user does not enforce unreadable file mode")
	}

	if err := CreateSecret(store, fileCreateTestKey, []byte("synthetic-new")); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("create = %v, want permission error", err)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	if secret, err := store.GetSecret(fileCreateTestKey); err != nil || string(secret) != "synthetic-existing" {
		t.Fatalf("existing secret = %q, %v", secret, err)
	}
}

func TestCreateSecretRejectsUnverifiedFileBackend(t *testing.T) {
	t.Parallel()

	layout := config.Layout{ConfigDir: t.TempDir(), DataDir: t.TempDir()}
	known := openFileCreateTestStore(t, layout)
	wrappedUnknown := newFileSafeKeyringIn(keyring.NewArrayKeyring(nil), layout.KeyringDir())

	wrongLock := sharedKeyringLock(filepath.Join(t.TempDir(), keyringLockFilename), defaultKeyringLockTimeout)
	for _, store := range []*KeyringStore{
		{ring: known.ring},
		{ring: known.ring, lock: wrongLock},
		{ring: wrappedUnknown, lock: known.lock},
	} {
		if err := CreateSecret(store, fileCreateTestKey, []byte("synthetic-new")); !errors.Is(err, ErrSecretCreateUnsupported) {
			t.Errorf("create = %v, want unsupported", err)
		}
	}

	if _, err := known.GetSecret(fileCreateTestKey); !errors.Is(err, keyring.ErrKeyNotFound) {
		t.Fatalf("rejected create wrote a file: %v", err)
	}
}

func TestCreateSecretFileBackendLocksOpenedDirectory(t *testing.T) {
	t.Parallel()

	layout := config.Layout{ConfigDir: t.TempDir(), DataDir: t.TempDir()}

	repository, err := Open(OpenOptions{
		Layout:      layout,
		Backend:     "file",
		Password:    "synthetic-password",
		PasswordSet: true,
		GOOS:        runtime.GOOS,
		openKeyringFn: func(cfg keyring.Config) (keyring.Keyring, error) {
			// The layout would now prefer legacy storage if resolved again.
			if mkdirErr := os.MkdirAll(layout.LegacyKeyringDir(), 0o700); mkdirErr != nil {
				return nil, fmt.Errorf("prepare synthetic legacy keyring: %w", mkdirErr)
			}

			return keyring.Open(cfg)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	store := repository.(*KeyringStore)
	if store.lock == nil || store.lock.path != filepath.Join(layout.PrimaryKeyringDir(), keyringLockFilename) {
		t.Fatalf("lock = %#v, want the opened primary directory", store.lock)
	}

	if createErr := CreateSecret(store, fileCreateTestKey, []byte("synthetic-new")); createErr != nil {
		t.Fatal(createErr)
	}

	name := fileSafeKey(fileCreateTestKey)
	if _, statErr := os.Lstat(filepath.Join(layout.PrimaryKeyringDir(), name)); statErr != nil {
		t.Fatalf("primary item: %v", statErr)
	}

	if _, statErr := os.Lstat(filepath.Join(layout.LegacyKeyringDir(), name)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unexpected legacy item: %v", statErr)
	}
}
