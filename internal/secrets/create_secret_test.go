package secrets

import (
	"errors"
	"testing"

	"github.com/99designs/keyring"
)

func TestCreateSecretRejectsUpsertOnlyBackend(t *testing.T) {
	t.Parallel()

	ring := keyring.NewArrayKeyring([]keyring.Item{keyringItem("existing", []byte("original"))})

	store := &KeyringStore{ring: ring}
	for _, key := range []string{"existing", "unused"} {
		if err := CreateSecret(store, key, []byte("new")); !errors.Is(err, ErrSecretCreateUnsupported) {
			t.Fatalf("CreateSecret(%q) = %v, want unsupported", key, err)
		}
	}

	if secret, err := store.GetSecret("existing"); err != nil || string(secret) != "original" {
		t.Fatalf("existing secret = %q, %v", secret, err)
	}

	if _, err := store.GetSecret("unused"); !errors.Is(err, keyring.ErrKeyNotFound) {
		t.Fatalf("unused secret lookup = %v, want not found", err)
	}
}
