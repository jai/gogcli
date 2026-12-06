package googleauth

import (
	"context"
	"errors"
	"testing"

	"github.com/openclaw/gogcli/internal/config"
)

func TestForkManualConsentModeIsBoundToState(t *testing.T) {
	store, err := NewManualStateStore(config.Layout{ConfigDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	opts := AuthorizeOptions{Client: "fixture", Scopes: []string{"scope"}, RedirectURI: testRedirectURI, ManualStateStore: store, RequireState: true}

	first, err := manualAuthSetup(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}

	same, err := manualAuthSetup(context.Background(), opts)
	if err != nil || !same.reused || same.state != first.state {
		t.Fatalf("same mode not reused: %v", err)
	}
	opts.DisableIncludeGrantedScopes = true

	second, err := manualAuthSetup(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}

	if second.reused || second.state == first.state || second.codeVerifier == first.codeVerifier {
		t.Error("opposite consent mode reused state/PKCE")
	}

	if _, err = validateManualState(opts, first.state, testRedirectURI); !errors.Is(err, errManualStateMismatch) {
		t.Errorf("incremental callback accepted by opt-out exchange: %v", err)
	}

	if _, err = validateManualState(opts, second.state, testRedirectURI); err != nil {
		t.Fatalf("matching opt-out callback rejected: %v", err)
	}

	opts.DisableIncludeGrantedScopes = false

	if _, err = validateManualState(opts, second.state, testRedirectURI); !errors.Is(err, errManualStateMismatch) {
		t.Errorf("opt-out callback accepted by incremental exchange: %v", err)
	}
}
