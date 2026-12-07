package oauthclient

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/99designs/keyring"

	"github.com/openclaw/gogcli/internal/config"
)

func TestCredentialsStoreReadsReadonlyMetadata(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		lock      bool
		plaintext bool
	}{
		{name: "legacy plaintext without lock", plaintext: true},
		{name: "keyring metadata without lock"},
		{name: "existing readonly lock", lock: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store, files, ring := newCredentialsStoreForTest(t)

			want := config.ClientCredentials{ClientID: "synthetic-id", ClientSecret: "synthetic-secret"}
			if tt.plaintext {
				if err := files.Write("legacy", want); err != nil {
					t.Fatal(err)
				}
			} else if err := files.WriteMetadata("legacy", want); err != nil {
				t.Fatal(err)
			}

			if err := ring.SetSecret("client/legacy/client-secret", []byte(want.ClientSecret)); err != nil {
				t.Fatal(err)
			}

			path, err := files.PathFor("legacy")
			if err != nil {
				t.Fatal(err)
			}

			lockPath := path + ".lock"
			if tt.lock {
				if err := os.WriteFile(lockPath, nil, 0o400); err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { _ = os.Chmod(lockPath, 0o600) })
			}

			dir := filepath.Dir(path)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

			if got, err := store.Read("legacy"); err != nil || got != want {
				t.Fatalf("readonly read = (%+v, %v), want %+v", got, err, want)
			}

			if !store.ClientSecretInKeyring("legacy") {
				t.Error("readonly keyring inspection missed the stored secret")
			}

			if !tt.lock {
				if _, err := os.Lstat(lockPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("readonly lookup created a lock: %v", err)
				}
			}
		})
	}
}

func TestCredentialsStoreReadonlyFailsClosedOnUnreadableLock(t *testing.T) {
	t.Parallel()

	store, files, ring := newCredentialsStoreForTest(t)

	const label = "occupied"
	if err := files.Write(label, config.ClientCredentials{ClientID: "synthetic-id", ClientSecret: "synthetic-secret"}); err != nil {
		t.Fatal(err)
	}

	if err := ring.SetSecret("client/occupied/client-secret", []byte("synthetic-secret")); err != nil {
		t.Fatal(err)
	}

	path, err := files.PathFor(label)
	if err != nil {
		t.Fatal(err)
	}

	if writeErr := os.WriteFile(path+".lock", nil, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}

	if chmodErr := os.Chmod(path+".lock", 0); chmodErr != nil {
		t.Fatal(chmodErr)
	}

	t.Cleanup(func() { _ = os.Chmod(path+".lock", 0o600) })

	file, err := os.Open(path + ".lock")
	if err == nil {
		_ = file.Close()

		t.Skip("filesystem or user does not enforce unreadable file mode")
	}

	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("opening unreadable lock = %v, want permission error", err)
	}

	if got, err := store.Read(label); !errors.Is(err, os.ErrPermission) || got != (config.ClientCredentials{}) {
		t.Errorf("unreadable lock read = (%+v, %v), want no pair and a permission error", got, err)
	}

	if store.ClientSecretInKeyring(label) {
		t.Error("keyring inspection bypassed an unreadable lock")
	}
}

type firstReadSecretStore struct {
	*memorySecretStore
	first      sync.Once
	beforeRead func()
	afterRead  func()
	firstErr   error
}

func (s *firstReadSecretStore) GetSecret(key string) ([]byte, error) {
	first := false
	s.first.Do(func() {
		first = true

		s.beforeRead()
	})

	value, err := s.memorySecretStore.GetSecret(key)
	if first {
		s.afterRead()

		if s.firstErr != nil {
			return nil, s.firstErr
		}
	}

	return value, err
}

func TestCredentialsStoreReadonlyRetriesWhenFirstWriterCreatesLock(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		firstErr error
	}{
		{name: "unlocked pair"},
		{name: "unlocked error", firstErr: keyring.ErrKeyNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, files, ring := newCredentialsStoreForTest(t)
			if err := files.WriteMetadata("legacy", config.ClientCredentials{ClientID: "old-id"}); err != nil {
				t.Fatal(err)
			}

			if err := ring.SetSecret("client/legacy/client-secret", []byte("old-secret")); err != nil {
				t.Fatal(err)
			}

			startedRead, finishRead, completedFirstRead := make(chan struct{}), make(chan struct{}), make(chan struct{})

			reader, err := NewCredentialsStore(files, &firstReadSecretStore{
				memorySecretStore: ring,
				beforeRead:        func() { close(startedRead); <-finishRead },
				afterRead:         func() { close(completedFirstRead) },
				firstErr:          tt.firstErr,
			})
			if err != nil {
				t.Fatal(err)
			}
			secretChanged, finishWrite := make(chan struct{}), make(chan struct{})

			writer, err := NewCredentialsStore(files, &pausingPairSecretStore{memorySecretStore: ring, afterChange: func() {
				close(secretChanged)
				<-finishWrite
			}})
			if err != nil {
				t.Fatal(err)
			}

			type result struct {
				creds config.ClientCredentials
				err   error
			}
			readDone := make(chan result, 1)

			go func() {
				creds, readErr := reader.Read("legacy")
				readDone <- result{creds, readErr}
			}()

			select {
			case <-startedRead:
			case <-time.After(5 * time.Second):
				close(finishRead)
				t.Fatal("reader did not reach the unlocked keyring read")
			}

			want := config.ClientCredentials{ClientID: "new-id", ClientSecret: "new-secret"}

			writeDone := make(chan error, 1)
			go func() { writeDone <- writer.Write("LEGACY", want, false) }()

			select {
			case <-secretChanged:
			case writeErr := <-writeDone:
				close(finishRead)
				t.Fatalf("first writer failed before changing the secret: %v", writeErr)
			case <-time.After(5 * time.Second):
				close(finishRead)
				close(finishWrite)
				t.Fatal("first writer did not reach the secret change")
			}

			close(finishRead)
			<-completedFirstRead

			select {
			case got := <-readDone:
				close(finishWrite)
				<-writeDone
				t.Fatalf("reader returned its unlocked result during the write: (%+v, %v)", got.creds, got.err)
			case <-time.After(50 * time.Millisecond):
				close(finishWrite)
			}

			if writeErr := <-writeDone; writeErr != nil {
				t.Fatal(writeErr)
			}

			if got := <-readDone; got.err != nil || got.creds != want {
				t.Fatalf("retried read = (%+v, %v), want %+v", got.creds, got.err, want)
			}
		})
	}
}
