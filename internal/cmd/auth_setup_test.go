package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openclaw/gogcli/internal/app"
	"github.com/openclaw/gogcli/internal/authclient"
	"github.com/openclaw/gogcli/internal/config"
	"github.com/openclaw/gogcli/internal/googleapi"
	"github.com/openclaw/gogcli/internal/googleauth"
	"github.com/openclaw/gogcli/internal/secrets"
)

func TestAuthSetupDryRun(t *testing.T) {
	var stdout bytes.Buffer
	ctx := newCmdRuntimeJSONOutputContext(t, &stdout, &bytes.Buffer{})
	err := (&AuthSetupCmd{
		Email:         "user@example.com",
		Project:       "gog-test-project",
		ServicesCSV:   "gmail,docs",
		CreateProject: true,
		EnableAPIs:    true,
		Credentials:   "/tmp/client.json",
		Login:         true,
	}).Run(ctx, nil, &RootFlags{DryRun: true, NoInput: true, ReadOnly: true})
	if ExitCode(err) != 0 {
		t.Fatalf("exit code = %d, want 0: %v", ExitCode(err), err)
	}

	var got struct {
		DryRun  bool   `json:"dry_run"`
		Op      string `json:"op"`
		Request struct {
			Project  string   `json:"project"`
			APIs     []string `json:"apis"`
			Readonly bool     `json:"readonly"`
		} `json:"request"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, stdout.String())
	}
	if !got.DryRun || got.Op != "auth.setup" || got.Request.Project != "gog-test-project" || !got.Request.Readonly {
		t.Fatalf("unexpected dry-run: %#v", got)
	}
	wantAPIs := []string{"docs.googleapis.com", "drive.googleapis.com", "gmail.googleapis.com"}
	if strings.Join(got.Request.APIs, ",") != strings.Join(wantAPIs, ",") {
		t.Fatalf("apis = %#v, want %#v", got.Request.APIs, wantAPIs)
	}
}

func TestAuthSetupGuidance(t *testing.T) {
	result := authSetupResult{
		Project:  "gog-test-project",
		Services: []string{"gmail", "drive"},
	}
	steps := authSetupNextSteps(&AuthSetupCmd{Email: "user@example.com"}, result, true, "work", true)
	joined := strings.Join(steps, "\n")
	for _, want := range []string{"auth/branding?project=gog-test-project", "auth/clients?project=gog-test-project", "gog --client work auth credentials", "gog --client work --readonly auth add user@example.com --services gmail,drive", "gog auth doctor --check"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("guidance missing %q:\n%s", want, joined)
		}
	}
}

func TestAuthSetupClientMatchesLoginResolution(t *testing.T) {
	ctx := authclient.WithClientResolver(context.Background(), func(email string, override string) (string, error) {
		if email != "user@example.com" || override != "" {
			t.Fatalf("resolver args = %q, %q", email, override)
		}

		return "mapped-client", nil
	})

	client, err := authSetupClient(ctx, "user@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if client != "mapped-client" {
		t.Fatalf("client = %q, want mapped-client", client)
	}
}

func TestAuthSetupValidation(t *testing.T) {
	tests := []struct {
		name string
		cmd  AuthSetupCmd
		want string
	}{
		{name: "invalid project", cmd: AuthSetupCmd{Project: "BAD"}, want: "invalid --gcloud-project"},
		{name: "login email", cmd: AuthSetupCmd{Project: "valid-project", Login: true}, want: "--login requires an email"},
		{name: "create project", cmd: AuthSetupCmd{CreateProject: true}, want: "--create-project requires --gcloud-project"},
		{name: "open console", cmd: AuthSetupCmd{OpenConsole: true, Credentials: "/not/read.json"}, want: "--open-console requires --gcloud-project"},
		{name: "personal with project", cmd: AuthSetupCmd{Personal: true, Project: "valid-project"}, want: "--personal cannot be combined with --gcloud-project"},
		{name: "personal with create project", cmd: AuthSetupCmd{Personal: true, CreateProject: true}, want: "--personal cannot be combined with --gcloud-project"},
		{name: "personal with enable apis", cmd: AuthSetupCmd{Personal: true, EnableAPIs: true}, want: "--personal cannot be combined with --gcloud-project"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			err := tt.cmd.Run(context.Background(), nil, &RootFlags{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestAuthSetupReadOnlyBlocksGcloudMutations(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	err := (&AuthSetupCmd{Project: "valid-project", CreateProject: true}).Run(context.Background(), nil, &RootFlags{ReadOnly: true})
	if !errors.Is(err, googleapi.ErrReadOnly) {
		t.Fatalf("error = %v, want ErrReadOnly", err)
	}
}

func TestAuthSetupPersonalGuidance(t *testing.T) {
	for _, tt := range []struct {
		name       string
		clientEnv  string
		flags      []string
		wantPrefix string
	}{
		{name: "default suggestion", wantPrefix: "gog --client personal"},
		{name: "ambient client", clientEnv: "shared", flags: []string{"--no-input"}, wantPrefix: "gog --client personal"},
		{name: "explicit client with readonly", clientEnv: "shared", flags: []string{"--client", "my-personal", "--readonly"}, wantPrefix: "gog --client my-personal --readonly"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GOG_CLIENT", tt.clientEnv)
			t.Setenv("GOG_READONLY", "false")
			args := append([]string{"--json"}, tt.flags...)
			args = append(args, "auth", "setup", "user@example.com", "--personal", "--services", "gmail,calendar,tasks")
			execution := executeWithTestRuntime(t, args, nil)
			if execution.err != nil {
				t.Fatal(execution.err)
			}

			var result authSetupResult
			if err := json.Unmarshal([]byte(execution.stdout), &result); err != nil {
				t.Fatalf("decode: %v\n%s", err, execution.stdout)
			}
			if result.Mode != "personal" || result.CredentialsSaved {
				t.Fatalf("unexpected result: %#v", result)
			}
			joined := strings.Join(result.NextSteps, "\n")
			for _, want := range []string{
				"signed in as user@example.com",
				googleCloudPersonalModeURL,
				`"Download JSON"`,
				"exact downloaded path using shell completion",
				"shell-escape the full path",
				"`" + tt.wantPrefix + ` auth setup user@example.com --personal --services gmail,calendar,tasks --credentials '/path/to/Downloads/client_secret_example.json' --login` + "`",
				"client_user_mismatch",
			} {
				if !strings.Contains(joined, want) {
					t.Fatalf("personal guidance missing %q:\n%s", want, joined)
				}
			}
			if tt.wantPrefix == "gog --client personal" && !strings.Contains(joined, "unused client label") {
				t.Fatalf("personal guidance missing the unused label instruction:\n%s", joined)
			}
			for _, unwanted := range []string{"`gog auth setup", "`gog --readonly auth setup", "auth credentials", "auth add", "gcloud"} {
				if strings.Contains(joined, unwanted) {
					t.Fatalf("personal guidance should not mention %q:\n%s", unwanted, joined)
				}
			}
			if tt.name == "default suggestion" {
				t.Run("shell path", func(t *testing.T) { checkPersonalSetupShellPath(t, joined) })
			}
		})
	}
}

func TestAuthSetupPersonalCredentials(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, tt := range []struct {
		name       string
		clientEnv  string
		flags      []string
		setupFlags []string
		wantErr    string
		wantClient string
	}{
		{name: "missing client", setupFlags: []string{"--personal"}, wantErr: "--client with an unused label"},
		{name: "ambient client", clientEnv: "shared", setupFlags: []string{"--personal"}, wantErr: "--client with an unused label"},
		{name: "blank client", flags: []string{"--client="}, setupFlags: []string{"--personal"}, wantErr: "--client with an unused label"},
		{name: "occupied uppercase default client", flags: []string{"--client", "DEFAULT"}, setupFlags: []string{"--personal"}, wantErr: "default OAuth client is reserved"},
		{name: "no-input login", flags: []string{"--no-input", "--client", "my-personal"}, setupFlags: []string{"--personal", "--login"}, wantErr: "--login requires interactive browser input"},
		{name: "explicit client with readonly", clientEnv: "shared", flags: []string{"--client", "my-personal", "--readonly"}, setupFlags: []string{"--personal"}, wantClient: "my-personal"},
		{name: "legacy default client", wantClient: config.DefaultClientName},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GOG_CLIENT", tt.clientEnv)
			root := t.TempDir()
			layout := config.Layout{ConfigDir: filepath.Join(root, "config"), DataDir: filepath.Join(root, "data")}
			files := config.NewClientCredentialsStore(layout)
			if err := files.WriteMetadata(config.DefaultClientName, config.ClientCredentials{ClientID: "original-client"}); err != nil {
				t.Fatal(err)
			}
			defaultPath, err := files.PathFor(config.DefaultClientName)
			if err != nil {
				t.Fatal(err)
			}
			original, err := os.ReadFile(defaultPath)
			if err != nil {
				t.Fatal(err)
			}
			input := filepath.Join(root, "client_secret_example (1).json")
			if writeErr := os.WriteFile(input, []byte(`{"installed":{"client_id":"example-client","client_secret":"example-secret"}}`), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}

			store := newMemSecretsStore()
			opened := false
			runtime := &app.Runtime{
				Layout: layout,
				Auth: app.AuthOperations{OpenSecretStore: func() (secrets.SecretStore, error) {
					opened = true
					return store, nil
				}},
			}
			args := append([]string{"--json"}, tt.flags...)
			args = append(args, "auth", "setup", "user@example.com", "--services", "gmail", "--credentials", input)
			args = append(args, tt.setupFlags...)
			execution := executeWithTestRuntime(t, args, runtime)

			if tt.wantClient != config.DefaultClientName {
				current, readErr := os.ReadFile(defaultPath)
				if readErr != nil || !bytes.Equal(current, original) {
					t.Errorf("shared default credentials changed: %s, %v", current, readErr)
				}
			}
			if tt.wantErr != "" {
				if execution.err == nil || !strings.Contains(execution.err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want %q", execution.err, tt.wantErr)
				}
				if opened {
					t.Error("rejected import opened the secret store")
				}
				entries, readErr := os.ReadDir(layout.DataDir)
				if readErr != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(defaultPath) {
					t.Errorf("unexpected files after rejected import: %v, %v", entries, readErr)
				}
				return
			}

			if execution.err != nil {
				t.Fatal(execution.err)
			}
			metadata, err := files.ReadMetadata(tt.wantClient)
			if err != nil || metadata.ClientID != "example-client" {
				t.Fatalf("imported metadata = %#v, %v", metadata, err)
			}
			var result authSetupResult
			if err := json.Unmarshal([]byte(execution.stdout), &result); err != nil {
				t.Fatalf("decode: %v\n%s", err, execution.stdout)
			}
			if !result.CredentialsSaved {
				t.Fatalf("credentials save missing from result: %#v", result)
			}
			if tt.wantClient == "my-personal" && !strings.Contains(strings.Join(result.NextSteps, "\n"), "gog --client my-personal --readonly auth add user@example.com --services gmail") {
				t.Fatalf("expected read-only login guidance for the saved client: %v", result.NextSteps)
			}
		})
	}
}

func TestAPIServiceIDsForServices(t *testing.T) {
	got, err := googleauth.APIServiceIDsForServices([]googleauth.Service{
		googleauth.ServiceSheets,
		googleauth.ServiceDocs,
		googleauth.ServiceDrive,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"docs.googleapis.com", "drive.googleapis.com", "sheets.googleapis.com"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}
