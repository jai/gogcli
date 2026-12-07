package oauthclient

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/99designs/keyring"

	"github.com/openclaw/gogcli/internal/config"
	"github.com/openclaw/gogcli/internal/secrets"
)

var errCredentialPairMismatch = errors.New("read returned a mismatched credential pair")

type pausingPairSecretStore struct {
	*memorySecretStore
	afterChange func()
}

func (s *pausingPairSecretStore) CreateSecret(key string, value []byte) error {
	s.mu.Lock()
	if _, exists := s.values[key]; exists {
		s.mu.Unlock()
		return secrets.ErrSecretAlreadyExists
	}

	s.values[key] = append([]byte(nil), value...)
	s.mu.Unlock()

	s.afterChange()

	return nil
}

func (s *pausingPairSecretStore) SetSecret(key string, value []byte) error {
	if err := s.memorySecretStore.SetSecret(key, value); err != nil {
		return err
	}

	s.afterChange()

	return nil
}

func TestCredentialsStoreSerializesCreateWithOrdinaryOperations(t *testing.T) {
	t.Parallel()

	created := config.ClientCredentials{ClientID: "created-id", ClientSecret: "created-secret"}

	replacement := config.ClientCredentials{ClientID: "replacement-id", ClientSecret: "replacement-secret"}
	for _, tt := range []struct {
		name string
		run  func(*CredentialsStore) error
		want config.ClientCredentials
	}{
		{name: "read", run: func(store *CredentialsStore) error {
			got, err := store.Read(" personal ")
			if err == nil && got != created {
				return fmt.Errorf("%w: %#v", errCredentialPairMismatch, got)
			}

			return err
		}, want: created},
		{name: "replace", run: func(store *CredentialsStore) error {
			return store.Write(" personal ", replacement, false)
		}, want: replacement},
		{name: "replace with plaintext", run: func(store *CredentialsStore) error {
			return store.Write(" personal ", replacement, true)
		}, want: replacement},
		{name: "delete", run: func(store *CredentialsStore) error {
			return store.Delete(" personal ")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ordinary, files, ring := newCredentialsStoreForTest(t)
			secretChanged := make(chan struct{})
			resume := make(chan struct{})

			creator, err := NewCredentialsStore(files, &pausingPairSecretStore{memorySecretStore: ring, afterChange: func() {
				close(secretChanged)
				<-resume
			}})
			if err != nil {
				t.Fatal(err)
			}

			assertCredentialOperationsSerialize(t, secretChanged, resume,
				func() error { return creator.Create("PERSONAL", created) },
				func() error { return tt.run(ordinary) },
			)

			got, err := ordinary.Read("personal")
			if tt.want.ClientID != "" {
				if err != nil || got != tt.want {
					t.Fatalf("final credential pair = %#v, %v, want %#v", got, err, tt.want)
				}

				return
			}

			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("deleted metadata read = %v, want not found", err)
			}

			if _, secretErr := ring.GetSecret("client/personal/client-secret"); !errors.Is(secretErr, keyring.ErrKeyNotFound) {
				t.Errorf("deleted secret read = %v, want not found", secretErr)
			}

			path, err := files.PathFor("personal")
			if err != nil {
				t.Fatal(err)
			}

			if _, err := os.Lstat(path + ".lock"); err != nil {
				t.Errorf("deletion did not retain the slot lock: %v", err)
			}
		})
	}
}

func TestCredentialsStoreReadWaitsForReplacementMetadata(t *testing.T) {
	t.Parallel()

	reader, files, ring := newCredentialsStoreForTest(t)
	if err := reader.Write("personal", config.ClientCredentials{ClientID: "old-id", ClientSecret: "old-secret"}, false); err != nil {
		t.Fatal(err)
	}
	replacement := config.ClientCredentials{ClientID: "new-id", ClientSecret: "new-secret"}
	secretChanged := make(chan struct{})
	resume := make(chan struct{})

	writer, err := NewCredentialsStore(files, &pausingPairSecretStore{memorySecretStore: ring, afterChange: func() {
		close(secretChanged)
		<-resume
	}})
	if err != nil {
		t.Fatal(err)
	}

	assertCredentialOperationsSerialize(t, secretChanged, resume,
		func() error { return writer.Write("PERSONAL", replacement, false) },
		func() error {
			got, err := reader.Read("personal")
			if err == nil && got != replacement {
				return fmt.Errorf("%w: %#v, want %#v", errCredentialPairMismatch, got, replacement)
			}

			return err
		},
	)
}

func assertCredentialOperationsSerialize(t *testing.T, secretChanged <-chan struct{}, resume chan<- struct{}, first, second func() error) {
	t.Helper()

	firstDone := make(chan error, 1)
	go func() { firstDone <- first() }()

	select {
	case <-secretChanged:
	case err := <-firstDone:
		t.Fatalf("credential operation ended before changing the secret: %v", err)
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("credential operation did not reach the secret change")
	}

	started := make(chan struct{})
	secondDone := make(chan error, 1)

	go func() {
		close(started)

		secondDone <- second()
	}()

	<-started
	var early bool

	select {
	case err := <-secondDone:
		early = true

		t.Errorf("concurrent operation finished before the pair was published: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(resume)

	if err := <-firstDone; err != nil {
		t.Error(err)
	}

	if !early {
		if err := <-secondDone; err != nil {
			t.Error(err)
		}
	}
}
