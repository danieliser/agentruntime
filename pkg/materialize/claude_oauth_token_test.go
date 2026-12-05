//go:build unix

package materialize

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	api "github.com/danieliser/agentruntime/pkg/api/schema"
	"github.com/danieliser/agentruntime/pkg/credentials"
)

const oauthTokenSentinel = "sk-ant-oat01-materializer-sentinel"

func placeOAuthToken(t *testing.T, dataDir string, mode os.FileMode) {
	t.Helper()
	dir := filepath.Join(dataDir, "credentials")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, credentials.ClaudeOAuthTokenFileName)
	if err := os.WriteFile(path, []byte(oauthTokenSentinel+"\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func placeSyncCache(t *testing.T, dataDir string) {
	t.Helper()
	path := filepath.Join(dataDir, "credentials", "claude-credentials.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":{"refreshToken":"sync-refresh"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertNoTokenInTree(t *testing.T, root string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(contents), oauthTokenSentinel) {
			t.Fatalf("OAuth token persisted in session file %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestClaudeOAuthTokenIsLaunchOnlyEnvWhenNoCredentialsFile(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	placeOAuthToken(t, dataDir, 0o600)
	for _, request := range []*api.SessionRequest{
		{Agent: "claude"},
		{Agent: "claude", Runtime: "docker", ProviderPermissions: &api.ProviderPermissions{Mode: "restricted", ApprovalPolicy: "on-request"}},
	} {
		result := mustMaterializeWithDataDir(t, request, "oauth-token-env", dataDir)
		if got := result.ProviderEnv[credentials.ClaudeOAuthTokenEnv]; got != oauthTokenSentinel {
			t.Fatalf("ProviderEnv token = %q, want sentinel", got)
		}
		if _, leaked := request.Env[credentials.ClaudeOAuthTokenEnv]; leaked {
			t.Fatal("daemon token entered the caller request env")
		}
		assertNoTokenInTree(t, dataDir+"/claude-sessions")
		result.CleanupFn()
	}
}

func TestClaudeOAuthTokenLosesToEveryCredentialsFile(t *testing.T) {
	t.Run("sync cache", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		placeOAuthToken(t, dataDir, 0o600)
		placeSyncCache(t, dataDir)
		result := mustMaterializeWithDataDir(t, &api.SessionRequest{Agent: "claude"}, "oauth-sync", dataDir)
		defer result.CleanupFn()
		if len(result.ProviderEnv) != 0 {
			t.Fatalf("token used despite sync cache: %v", result.ProviderEnv)
		}
	})
	t.Run("host credentials", func(t *testing.T) {
		dataDir := t.TempDir()
		home := t.TempDir()
		t.Setenv("HOME", home)
		placeOAuthToken(t, dataDir, 0o600)
		if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"refreshToken":"host"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		result := mustMaterializeWithDataDir(t, &api.SessionRequest{Agent: "claude"}, "oauth-host", dataDir)
		defer result.CleanupFn()
		if len(result.ProviderEnv) != 0 {
			t.Fatalf("token used despite host credentials: %v", result.ProviderEnv)
		}
	})
	t.Run("explicit credentials_path", func(t *testing.T) {
		dataDir := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		placeOAuthToken(t, dataDir, 0o600)
		explicit := filepath.Join(t.TempDir(), "creds.json")
		if err := os.WriteFile(explicit, []byte(`{"claudeAiOauth":{"refreshToken":"explicit"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		result := mustMaterializeWithDataDir(t, &api.SessionRequest{Agent: "claude", Claude: &api.ClaudeConfig{CredentialsPath: explicit}}, "oauth-explicit", dataDir)
		defer result.CleanupFn()
		if len(result.ProviderEnv) != 0 {
			t.Fatalf("token used despite explicit credentials: %v", result.ProviderEnv)
		}
	})
}

func TestClaudeOAuthTokenYieldsToCallerProviderAuth(t *testing.T) {
	for _, name := range []string{credentials.ClaudeOAuthTokenEnv, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		dataDir := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		placeOAuthToken(t, dataDir, 0o600)
		request := &api.SessionRequest{Agent: "claude", Env: map[string]string{name: "caller-value"}, SecretGrants: []string{name}}
		result := mustMaterializeWithDataDir(t, request, "oauth-caller", dataDir)
		if len(result.ProviderEnv) != 0 {
			t.Fatalf("%s: daemon token overrode caller auth: %v", name, result.ProviderEnv)
		}
		result.CleanupFn()
	}
}

func TestClaudeOAuthTokenExcludedFromRestrictedAndLocalPaths(t *testing.T) {
	for name, request := range map[string]*api.SessionRequest{
		"execution policy": {Agent: "claude", ExecutionPolicy: &api.ExecutionPolicy{
			Version: "1.0", Workspace: "ephemeral", Filesystem: "read_only", Network: "public_https",
			AllowedTools: []string{}, MCPServers: []string{}, HostMounts: []string{}, ApprovalPolicy: "never",
		}},
		"restricted local": {Agent: "claude", Runtime: "local", ProviderPermissions: &api.ProviderPermissions{Mode: "restricted", ApprovalPolicy: "on-request", Tools: "file_only"}},
		"local":            {Agent: "claude", Runtime: "local"},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			placeOAuthToken(t, dataDir, 0o600)
			result, err := Materialize(request, "oauth-excluded", dataDir)
			if err != nil {
				t.Fatal(err)
			}
			defer result.CleanupFn()
			if len(result.ProviderEnv) != 0 {
				t.Fatalf("token reached excluded path: %v", result.ProviderEnv)
			}
			assertNoTokenInTree(t, dataDir+"/claude-sessions")
		})
	}
}

func TestClaudeOAuthTokenUnsafeFileFailsLaunchWithoutValue(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	placeOAuthToken(t, dataDir, 0o644)
	_, err := Materialize(&api.SessionRequest{Agent: "claude"}, "oauth-unsafe", dataDir)
	if !errors.Is(err, credentials.ErrClaudeOAuthTokenRefused) {
		t.Fatalf("err = %v, want refusal", err)
	}
	if strings.Contains(err.Error(), oauthTokenSentinel) {
		t.Fatal("refusal leaked the token")
	}
}

func TestClaudeOAuthTokenNeverGivenToCodex(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	placeOAuthToken(t, dataDir, 0o600)
	result := mustMaterializeWithDataDir(t, &api.SessionRequest{Agent: "codex"}, "oauth-codex", dataDir)
	defer result.CleanupFn()
	if len(result.ProviderEnv) != 0 {
		t.Fatalf("Codex received Claude token: %v", result.ProviderEnv)
	}
}
