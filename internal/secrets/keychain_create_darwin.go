//go:build darwin && cgo

package secrets

import (
	"errors"
	"fmt"
	"reflect"

	gokeychain "github.com/99designs/go-keychain"
	"github.com/99designs/keyring"
)

type keychainCreateKeyring struct {
	keyring.Keyring
	service string
	trust   bool
	query   func(gokeychain.Item) ([]gokeychain.QueryResult, error)
	add     func(gokeychain.Item) error
}

func withNativeKeychainCreate(ring keyring.Keyring, raw keyring.Keyring, service string, trust bool) keyring.Keyring {
	// The pinned adapter does not expose the backend selected by Open.
	typ := reflect.TypeOf(raw)
	if typ == nil || typ.Kind() != reflect.Pointer || typ.Elem().PkgPath() != "github.com/99designs/keyring" || typ.Elem().Name() != "keychain" {
		return ring
	}

	return &keychainCreateKeyring{
		Keyring: ring,
		service: service,
		trust:   trust,
		query:   gokeychain.QueryItem,
		add:     gokeychain.AddItem,
	}
}

func (k *keychainCreateKeyring) Create(item keyring.Item) error {
	query := k.genericPassword(item.Key)
	query.SetMatchLimit(gokeychain.MatchLimitOne)
	query.SetReturnAttributes(true)

	results, err := k.query(query)
	if err != nil && !errors.Is(err, gokeychain.ErrorItemNotFound) {
		return fmt.Errorf("inspect Keychain item: %w", err)
	}

	if len(results) != 0 {
		return ErrSecretAlreadyExists
	}

	entry := k.genericPassword(item.Key)
	entry.SetLabel(item.Label)
	entry.SetDescription(item.Description)
	entry.SetData(item.Data)
	// Match the pinned adapter's access policy for newly created items.
	access := gokeychain.Access{Label: item.Label}
	if !k.trust || item.KeychainNotTrustApplication {
		access.TrustedApplications = []string{}
	}

	entry.SetAccess(&access)

	// Keep the caller waiting for a definitive result from SecItemAdd.
	// A duplicate may appear after the search, including from another --home.
	addErr := k.add(entry)
	if errors.Is(addErr, gokeychain.ErrorDuplicateItem) {
		return fmt.Errorf("%w: %w", ErrSecretAlreadyExists, addErr)
	}

	if addErr != nil {
		return fmt.Errorf("add Keychain item: %w", addErr)
	}

	return nil
}

func (k *keychainCreateKeyring) genericPassword(account string) gokeychain.Item {
	item := gokeychain.NewItem()
	item.SetSecClass(gokeychain.SecClassGenericPassword)
	item.SetService(k.service)
	item.SetAccount(account)

	return item
}
