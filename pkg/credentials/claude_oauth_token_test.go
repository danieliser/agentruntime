//go:build unix

package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testOAuthToken = "sk-ant-oat01-test-token-value"

func writeOAuthTokenFile(t *testing.T, dataDir, contents string, mode os.FileMode) string {
	t.Helper()
	dir := filepath.Join(dataDir, credentialsSubdir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ClaudeOAuthTokenFileName)
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertRefusedWithoutValue(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrClaudeOAuthTokenRefused) {
		t.Fatalf("error = %v, want ErrClaudeOAuthTokenRefused", err)
	}
	if strings.Contains(err.Error(), testOAuthToken) {
		t.Fatalf("refusal leaked the token: %v", err)
	}
}

func TestReadClaudeOAuthTokenAbsentIsNotAnError(t *testing.T) {
	token, err := ReadClaudeOAuthToken(t.TempDir())
	if err != nil || token != "" {
		t.Fatalf("absent token = %q, %v; want empty, nil", token, err)
	}
	token, err = ReadClaudeOAuthToken("")
	if err != nil || token != "" {
		t.Fatalf("empty data dir = %q, %v; want empty, nil", token, err)
	}
}

func TestReadClaudeOAuthTokenTrimsPrivateFile(t *testing.T) {
	dataDir := t.TempDir()
	writeOAuthTokenFile(t, dataDir, "  "+testOAuthToken+"\n", 0o600)
	token, err := ReadClaudeOAuthToken(dataDir)
	if err != nil || token != testOAuthToken {
		t.Fatalf("token = %q, %v; want %q", token, err, testOAuthToken)
	}
}

func TestReadClaudeOAuthTokenRefusesWrongMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o400, 0o700} {
		dataDir := t.TempDir()
		writeOAuthTokenFile(t, dataDir, testOAuthToken, mode)
		_, err := ReadClaudeOAuthToken(dataDir)
		assertRefusedWithoutValue(t, err)
	}
}

func TestReadClaudeOAuthTokenRefusesForeignOwner(t *testing.T) {
	dataDir := t.TempDir()
	writeOAuthTokenFile(t, dataDir, testOAuthToken, 0o600)
	previous := daemonUID
	daemonUID = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { daemonUID = previous })
	_, err := ReadClaudeOAuthToken(dataDir)
	assertRefusedWithoutValue(t, err)
}

func TestReadClaudeOAuthTokenRefusesSymlinkAndDirectory(t *testing.T) {
	dataDir := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte(testOAuthToken), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(dataDir, credentialsSubdir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, ClaudeOAuthTokenFileName)); err != nil {
		t.Fatal(err)
	}
	_, err := ReadClaudeOAuthToken(dataDir)
	assertRefusedWithoutValue(t, err)

	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, credentialsSubdir, ClaudeOAuthTokenFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = ReadClaudeOAuthToken(other)
	assertRefusedWithoutValue(t, err)
}

func TestReadClaudeOAuthTokenRefusesMalformedContents(t *testing.T) {
	for name, contents := range map[string]string{
		"empty":      "\n",
		"two lines":  testOAuthToken + "\nsecond",
		"inner tab":  "sk-ant\toat",
		"inner nul":  "sk-ant\x00oat",
		"oversized":  strings.Repeat("a", maxClaudeOAuthTokenBytes+1),
		"inner bell": "sk-ant\aoat",
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := t.TempDir()
			writeOAuthTokenFile(t, dataDir, contents, 0o600)
			_, err := ReadClaudeOAuthToken(dataDir)
			assertRefusedWithoutValue(t, err)
		})
	}
}
