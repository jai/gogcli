package cmd

import (
	"context"
	"errors"

	"github.com/openclaw/gogcli/internal/app"
	"github.com/openclaw/gogcli/internal/config"
	"github.com/openclaw/gogcli/internal/oauthclient"
)

func createPersonalAuthSetupCredentials(ctx context.Context, client string, credentials config.ClientCredentials) error {
	client, err := normalizeClientForFlag(client)
	if err != nil {
		return err
	}
	if client == config.DefaultClientName {
		return usage("the default OAuth client is reserved. Choose an unused --client label for Personal setup")
	}

	files, err := commandClientCredentialsStore(ctx)
	if err != nil {
		return err
	}
	runtime, ok := app.FromContext(ctx)
	if !ok || runtime.Auth.OpenSecretStore == nil {
		return errOAuthCredentialSecretStoreRequired
	}
	store, err := oauthclient.NewCredentialsStoreWithSecretStoreOpener(files, runtime.Auth.OpenSecretStore)
	if err != nil {
		return err
	}
	createErr := store.Create(client, credentials)
	if errors.Is(createErr, oauthclient.ErrCredentialsAlreadyExist) {
		return usagef("OAuth client %q is already occupied. Choose an unused --client label for Personal setup", client)
	}
	return createErr
}
