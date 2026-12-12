package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openclaw/gogcli/internal/config"
	"github.com/openclaw/gogcli/internal/errfmt"
	"github.com/openclaw/gogcli/internal/googleauth"
)

func TestAuthServiceAccountGmailScopePersistence(t *testing.T) {
	for _, keyring := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "keyring"}[keyring], func(t *testing.T) {
			root := t.TempDir()
			runtime := runtimeWithAuthStore(newMemSecretsStore())
			runtime.ServiceAccounts = config.NewServiceAccountStore(config.Layout{ConfigDir: root, DataDir: root, ExplicitData: true})
			// Keep one keyring instance across write and read.
			secrets := newMemSecretsStore()
			runtime.ServiceAccounts = runtime.ServiceAccounts.WithSecrets(func() (config.ServiceAccountSecrets, error) { return secrets, nil })
			keyPath := filepath.Join(root, "input.json")
			if err := os.WriteFile(keyPath, []byte(`{"type":"service_account","client_email":"fixture@example.com"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"auth", "service-account", "set", "user@example.com", "--key", keyPath, "--gmail-scope", "send", "--dwd-scopes", "https://www.googleapis.com/auth/gmail.send"}
			if keyring {
				args = append(args, "--keyring")
			}
			captureStdout(t, func() {
				if err := executeWithRuntime(args, runtime); err != nil {
					t.Fatal(err)
				}
			})
			file, exists, err := runtime.ServiceAccounts.Read("user@example.com", false)
			if err != nil || !exists {
				t.Fatalf("read: exists=%t err=%v", exists, err)
			}
			mode, scopes, err := googleauth.ServiceAccountGmailScopes(file.Data)
			if err != nil || mode != googleauth.GmailScopeSend || len(scopes) != 1 {
				t.Fatalf("%s %v %v", mode, scopes, err)
			}
			out := captureStdout(t, func() {
				if err := executeWithRuntime([]string{"--json", "auth", "service-account", "status", "user@example.com"}, runtime); err != nil {
					t.Fatal(err)
				}
			})
			if !strings.Contains(out, `"gmail_scope": "send"`) {
				t.Fatalf("status: %s", out)
			}
			bad := append([]string(nil), args...)
			for i, arg := range bad {
				if arg == "--dwd-scopes" {
					bad[i+1] = "https://www.googleapis.com/auth/gmail.readonly"
				}
			}
			if err := executeWithRuntime(bad, runtime); err == nil {
				t.Fatal("missing DWD grant accepted")
			}
		})
	}
}

func TestAuthServiceAccountGmailScopeRecovery(t *testing.T) {
	const email = "user@example.com"
	for _, tc := range []struct {
		name, preset, sourcePreset, hint string
		legacy                           bool
		malformed                        string
	}{
		{"known restricted preset", "send", "", "--gmail-scope send", false, ""},
		{"source JSON had a broader preset", "send", "full", "--gmail-scope send", false, ""},
		{"unscoped key", "", "", "--keyring", false, ""},
		{"legacy reference without metadata", "", "", "choose the original Gmail preset", true, ""},
		{"malformed boolean", "", "", "choose the original Gmail preset", true, "false"},
		{"malformed number", "", "", "choose the original Gmail preset", true, "17"},
		{"malformed object", "", "", "choose the original Gmail preset", true, "{}"},
		{"malformed array", "", "", "choose the original Gmail preset", true, "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			secrets := newMemSecretsStore()
			runtime := runtimeWithAuthStore(secrets)
			store := config.NewServiceAccountStore(config.Layout{DataDir: root, ExplicitData: true})
			runtime.ServiceAccounts = store.WithSecrets(func() (config.ServiceAccountSecrets, error) { return secrets, nil })
			keyPath := filepath.Join(root, "input.json")
			original := []byte(`{"type":"service_account","client_email":"fixture@example.com"}`)
			if tc.sourcePreset != "" {
				var err error
				original, err = googleauth.WithServiceAccountGmailScope(original, googleauth.GmailScopeMode(tc.sourcePreset))
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(keyPath, original, 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"auth", "service-account", "set", email, "--key", keyPath, "--keyring"}
			runSet := func(args []string) error {
				t.Helper()
				var err error
				captureStdout(t, func() { err = executeWithRuntime(args, runtime) })
				return err
			}
			if tc.legacy {
				reference := `{"gog_keyring_key":"service-account/user@example.com/legacy-fixture"`
				if tc.malformed != "" {
					reference += `,"gog_gmail_scope":` + tc.malformed
				}
				reference += "}"
				if err := os.WriteFile(store.Path(email), []byte(reference), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				setup := append([]string{}, args...)
				if tc.preset != "" {
					setup = append(setup, "--gmail-scope", tc.preset)
				}
				if err := runSet(setup); err != nil {
					t.Fatal(err)
				}
				clear(secrets.secrets)
			}

			statusErr := executeWithRuntime([]string{"auth", "service-account", "status", email}, runtime)
			hint := errfmt.Format(statusErr)
			if !strings.Contains(hint, "is missing from the keyring") || !strings.Contains(hint, tc.hint) || strings.Contains(hint, "gog auth add") {
				t.Errorf("unexpected recovery hint: %s", hint)
			}
			want := tc.preset
			if tc.legacy {
				if err := runSet(args); err == nil || !strings.Contains(errfmt.Format(err), tc.hint) {
					t.Fatalf("recovery without explicit choice: %v", err)
				}
				if len(secrets.secrets) != 0 {
					t.Fatal("ambiguous recovery saved a key")
				}
				want = "readonly"
				args = append(args, "--gmail-scope", want)
			}
			if err := runSet(args); err != nil {
				t.Fatal(err)
			}
			file, exists, err := store.Read(email, false)
			if err != nil || !exists {
				t.Fatalf("read recovered key: exists=%t err=%v", exists, err)
			}
			got, _, err := googleauth.ServiceAccountGmailScopes(file.Data)
			if err != nil || string(got) != want {
				t.Fatalf("recovered preset=%q, want %q (err=%v)", got, want, err)
			}
		})
	}
}
