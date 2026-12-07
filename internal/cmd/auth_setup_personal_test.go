package cmd

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openclaw/gogcli/internal/app"
	"github.com/openclaw/gogcli/internal/config"
	"github.com/openclaw/gogcli/internal/oauthclient"
	"github.com/openclaw/gogcli/internal/secrets"
)

func (s *memSecretsStore) CreateSecret(key string, value []byte) error {
	if _, exists := s.secrets[key]; exists {
		return secrets.ErrSecretAlreadyExists
	}
	return s.SetSecret(key, value)
}

type personalSecretTestStore struct {
	secrets.SecretStore
	create func(string, []byte) error
}

func (s personalSecretTestStore) CreateSecret(key string, value []byte) error {
	return s.create(key, value)
}

func checkPersonalSetupShellPath(t *testing.T, guidance string) {
	t.Helper()

	shell, err := exec.LookPath("zsh")
	if err != nil {
		shell, err = exec.LookPath("sh")
		if err != nil {
			t.Skip("zsh and sh unavailable")
		}
	}
	_, tail, found := strings.Cut(guidance, "`gog --client personal auth setup ")
	if !found {
		t.Fatalf("missing Personal setup command: %s", guidance)
	}
	args, _, _ := strings.Cut(tail, "`")
	path := "/path/to/Downloads/client_secret_${TEAM}`printf altered` (1).json"
	args = strings.Replace(args, "/path/to/Downloads/client_secret_example.json", path, 1)
	stub := "gog() { printf '%s\\000' \"$@\"; }\nTEAM=expanded\n"
	// The command runs only the shell function above, which prints its arguments.
	cmd := exec.CommandContext(t.Context(), shell, "-c", stub+"gog --client personal auth setup "+args)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run shell stub: %v\n%s", err, output)
	}
	want := strings.Join([]string{"--client", "personal", "auth", "setup", "user@example.com", "--personal", "--services", "gmail,calendar,tasks", "--credentials", path, "--login", ""}, "\x00")
	if string(output) != want {
		t.Fatalf("shell arguments = %q, want %q", output, want)
	}
}

func TestAuthSetupPersonalRejectsOccupiedSlots(t *testing.T) {
	for _, tt := range []struct {
		name      string
		client    string
		entry     string
		contents  string
		wantErr   string
		opensRing bool
	}{
		{name: "default without metadata remains reserved", client: "DEFAULT", wantErr: "default OAuth client is reserved"},
		{name: "named metadata", client: "PERSONAL", entry: "data/credentials-personal.json", contents: `{"client_id":"existing"}`, wantErr: `OAuth client "personal" is already occupied`},
		{name: "malformed metadata", client: "PERSONAL", entry: "data/credentials-personal.json", contents: `{malformed`, wantErr: `OAuth client "personal" is already occupied`},
		{name: "legacy metadata", client: "PERSONAL", entry: "config/credentials-personal.json", contents: `{"client_id":"existing"}`, wantErr: `OAuth client "personal" is already occupied`},
		{name: "unavailable legacy metadata", client: "PERSONAL", entry: "config", contents: "not a directory", wantErr: "inspect OAuth client metadata"},
		{name: "orphaned secret", client: "PERSONAL", wantErr: `OAuth client "personal" is already occupied`, opensRing: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			layout := config.Layout{ConfigDir: filepath.Join(root, "config"), DataDir: filepath.Join(root, "data")}
			if tt.entry != "" {
				path := filepath.Join(root, tt.entry)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tt.contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			input := filepath.Join(root, "download.json")
			if err := os.WriteFile(input, []byte(`{"installed":{"client_id":"new","client_secret":"new-secret"}}`), 0o600); err != nil {
				t.Fatal(err)
			}

			ring := newMemSecretsStore()
			key, err := oauthclient.ClientSecretKey(tt.client)
			if err != nil {
				t.Fatal(err)
			}
			if err := ring.SetSecret(key, []byte("existing-secret")); err != nil {
				t.Fatal(err)
			}
			opened := false
			runtime := &app.Runtime{
				Layout: layout,
				Auth: app.AuthOperations{OpenSecretStore: func() (secrets.SecretStore, error) {
					opened = true
					return ring, nil
				}},
			}
			result := executeWithTestRuntime(t, []string{"--client", tt.client, "auth", "setup", "--personal", "--credentials", input}, runtime)
			if result.err == nil || !strings.Contains(result.err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want %q", result.err, tt.wantErr)
			}
			if opened != tt.opensRing {
				t.Errorf("secret store opened = %t, want %t", opened, tt.opensRing)
			}
			if secret, readErr := ring.GetSecret(key); readErr != nil || string(secret) != "existing-secret" {
				t.Errorf("existing secret changed: %q, %v", secret, readErr)
			}
			if tt.entry != "" {
				if data, readErr := os.ReadFile(filepath.Join(root, tt.entry)); readErr != nil || string(data) != tt.contents {
					t.Errorf("existing entry changed: %q, %v", data, readErr)
				}
			}
			if !strings.HasPrefix(tt.entry, "data/") {
				path, pathErr := layout.ClientCredentialsPathFor(tt.client)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("rejected import created metadata: %v", statErr)
				}
			}
		})
	}
}

func TestAuthSetupPersonalConcurrentImports(t *testing.T) {
	root := t.TempDir()
	layout := config.Layout{ConfigDir: filepath.Join(root, "config"), DataDir: filepath.Join(root, "data")}
	ring := newMemSecretsStore()
	firstOpened := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstContext := app.WithRuntime(t.Context(), &app.Runtime{
		Layout: layout,
		Auth: app.AuthOperations{OpenSecretStore: func() (secrets.SecretStore, error) {
			close(firstOpened)
			<-releaseFirst
			return ring, nil
		}},
	})
	secondContext := app.WithRuntime(t.Context(), &app.Runtime{
		Layout: layout,
		Auth: app.AuthOperations{OpenSecretStore: func() (secrets.SecretStore, error) {
			return nil, errors.New("second import unexpectedly opened the secret store")
		}},
	})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- createPersonalAuthSetupCredentials(firstContext, "PERSONAL", config.ClientCredentials{ClientID: "first", ClientSecret: "first-secret"})
	}()
	select {
	case <-firstOpened:
	case err := <-firstDone:
		t.Fatalf("first import ended before opening its store: %v", err)
	}

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- createPersonalAuthSetupCredentials(secondContext, "personal", config.ClientCredentials{ClientID: "second", ClientSecret: "second-secret"})
	}()
	select {
	case err := <-secondDone:
		close(releaseFirst)
		<-firstDone
		t.Fatalf("second import finished while the slot was locked: %v", err)
	case <-time.After(50 * time.Millisecond):
		close(releaseFirst)
	}
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err == nil || !strings.Contains(err.Error(), `OAuth client "personal" is already occupied`) {
		t.Fatalf("second import error = %v, want occupied slot", err)
	}

	store, err := oauthclient.NewCredentialsStore(config.NewClientCredentialsStore(layout), ring)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.Read("personal")
	if err != nil || saved.ClientID != "first" || saved.ClientSecret != "first-secret" {
		t.Fatalf("first import credentials changed: %#v, %v", saved, err)
	}
}

func TestAuthSetupPersonalConcurrentImportsAcrossHomes(t *testing.T) {
	ring := newMemSecretsStore()
	var mu sync.Mutex
	entered := make(chan string, 2)
	release := make(chan struct{})
	shared := personalSecretTestStore{create: func(key string, value []byte) error {
		entered <- key
		<-release
		mu.Lock()
		defer mu.Unlock()
		return ring.CreateSecret(key, value)
	}}
	clients := []string{"PERSONAL", "personal"}
	ids := []string{"first", "second"}
	layouts := make([]config.Layout, len(clients))
	type result struct {
		index int
		err   error
	}
	results := make(chan result, len(clients))
	for i, client := range clients {
		layout, err := config.NewSystemResolver(t.TempDir()).Resolve(config.PathKindConfig, config.PathKindData)
		if err != nil {
			t.Fatal(err)
		}
		layouts[i] = layout
		ctx := app.WithRuntime(t.Context(), &app.Runtime{
			Layout: layout,
			Auth: app.AuthOperations{OpenSecretStore: func() (secrets.SecretStore, error) {
				return shared, nil
			}},
		})
		go func() {
			importErr := createPersonalAuthSetupCredentials(ctx, client, config.ClientCredentials{ClientID: ids[i], ClientSecret: ids[i] + "-secret"})
			results <- result{index: i, err: importErr}
		}()
	}
	key, err := oauthclient.ClientSecretKey("personal")
	if err != nil {
		t.Fatal(err)
	}
	for range clients {
		select {
		case actual := <-entered:
			if actual != key {
				t.Errorf("attempt used key %q, want %q", actual, key)
			}
		case early := <-results:
			close(release)
			t.Fatalf("import %d exited before both homes reached the shared store: %v", early.index, early.err)
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("both home-specific locks did not reach the shared store")
		}
	}
	close(release)
	attempts := make([]result, 0, len(clients))
	for range clients {
		attempts = append(attempts, <-results)
	}

	successes := 0
	for _, attempt := range attempts {
		files := config.NewClientCredentialsStore(layouts[attempt.index])
		if attempt.err == nil {
			successes++
			metadata, readErr := files.ReadMetadata("personal")
			secret, secretErr := ring.GetSecret(key)
			id := ids[attempt.index]
			if readErr != nil || secretErr != nil || metadata.ClientID != id || string(secret) != id+"-secret" {
				t.Errorf("winner's metadata and secret do not match: %q, %q, %v, %v", metadata.ClientID, secret, readErr, secretErr)
			}
			continue
		}
		if !strings.Contains(attempt.err.Error(), `OAuth client "personal" is already occupied`) {
			t.Errorf("losing import error = %v", attempt.err)
		}
		path, pathErr := files.PathFor("personal")
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("losing import wrote metadata: %v", statErr)
		}
	}
	if successes != 1 {
		t.Fatalf("successful imports = %d, want exactly one", successes)
	}
}

func TestAuthSetupPersonalRejectsUnavailableSecretCreation(t *testing.T) {
	for _, tt := range []struct {
		name string
		run  secrets.SecretStore
		want error
	}{
		{name: "unsupported", run: struct{ secrets.SecretStore }{newMemSecretsStore()}, want: secrets.ErrSecretCreateUnsupported},
		{name: "denied", run: personalSecretTestStore{create: func(string, []byte) error { return os.ErrPermission }}, want: os.ErrPermission},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			layout := config.Layout{ConfigDir: filepath.Join(root, "config"), DataDir: filepath.Join(root, "data")}
			ctx := app.WithRuntime(t.Context(), &app.Runtime{
				Layout: layout,
				Auth: app.AuthOperations{OpenSecretStore: func() (secrets.SecretStore, error) {
					return tt.run, nil
				}},
			})
			err := createPersonalAuthSetupCredentials(ctx, "personal", config.ClientCredentials{ClientID: "example", ClientSecret: "example-secret"})
			if !errors.Is(err, tt.want) {
				t.Fatalf("import error = %v, want %v", err, tt.want)
			}
			path, err := layout.ClientCredentialsPathFor("personal")
			if err != nil {
				t.Fatal(err)
			}
			if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("failed import wrote metadata: %v", statErr)
			}
		})
	}
}
