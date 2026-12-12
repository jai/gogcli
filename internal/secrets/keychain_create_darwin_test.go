//go:build darwin && cgo

package secrets

import (
	"errors"
	"reflect"
	"testing"

	gokeychain "github.com/99designs/go-keychain"
)

func TestCreateSecretNativeKeychainBoundary(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		queryErr    error
		found       bool
		addErr      error
		wantsAdd    bool
		wantErr     error
		trust       bool
		nativeError error
	}{
		{name: "lookup denied with no results", queryErr: gokeychain.ErrorAuthFailed, wantErr: gokeychain.ErrorAuthFailed},
		{name: "visible existing entry", found: true, wantErr: ErrSecretAlreadyExists},
		{name: "access denied at add", wantsAdd: true, addErr: gokeychain.ErrorInteractionNotAllowed, wantErr: gokeychain.ErrorInteractionNotAllowed},
		{name: "duplicate at add after empty lookup", wantsAdd: true, addErr: gokeychain.ErrorDuplicateItem, wantErr: ErrSecretAlreadyExists, nativeError: gokeychain.ErrorDuplicateItem},
		{name: "trusted creation", wantsAdd: true, trust: true},
		{name: "untrusted creation", wantsAdd: true, queryErr: gokeychain.ErrorItemNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const service = "fake-keychain-service"
			const account = "client/personal/client-secret"
			const secret = "synthetic-only"
			item := keyringItem(account, []byte(secret))
			identity := func() gokeychain.Item {
				entry := gokeychain.NewItem()
				entry.SetSecClass(gokeychain.SecClassGenericPassword)
				entry.SetService(service)
				entry.SetAccount(account)

				return entry
			}
			calls := 0
			ring := &keychainCreateKeyring{
				service: service,
				trust:   tt.trust,
				query: func(query gokeychain.Item) ([]gokeychain.QueryResult, error) {
					want := identity()
					want.SetMatchLimit(gokeychain.MatchLimitOne)
					want.SetReturnAttributes(true)

					if !reflect.DeepEqual(query, want) {
						t.Error("native query did not request only the intended item's attributes")
					}

					if tt.found {
						return []gokeychain.QueryResult{{Service: service, Account: account}}, tt.queryErr
					}

					return nil, tt.queryErr
				},
				add: func(entry gokeychain.Item) error {
					calls++
					want := identity()
					want.SetLabel(item.Label)
					want.SetDescription(item.Description)
					want.SetData(item.Data)

					access := gokeychain.Access{Label: item.Label}
					if !tt.trust {
						access.TrustedApplications = []string{}
					}

					want.SetAccess(&access)

					if !reflect.DeepEqual(entry, want) {
						t.Error("native add did not preserve the item's identity, content, and access policy")
					}

					return tt.addErr
				},
			}
			store := &KeyringStore{ring: ring}

			err := CreateSecret(store, account, item.Data)
			if !errors.Is(err, tt.wantErr) || (tt.nativeError != nil && !errors.Is(err, tt.nativeError)) {
				t.Errorf("CreateSecret = %v, want %v (native status %v)", err, tt.wantErr, tt.nativeError)
			}

			if calls > 1 || (calls == 1) != tt.wantsAdd {
				t.Errorf("native add calls = %d, want add = %t", calls, tt.wantsAdd)
			}
		})
	}
}
