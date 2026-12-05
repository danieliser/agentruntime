package credentials

import (
	"errors"
	"path/filepath"
	"strings"
)

const (
	// ClaudeOAuthTokenFileName holds a long-lived token from `claude setup-token`
	// under {dataDir}/credentials/. It is the credential source for hosts with
	// no Keychain or Claude credentials file, such as a Linux Docker deployment.
	ClaudeOAuthTokenFileName = "claude-oauth-token"
	// ClaudeOAuthTokenEnv is the provider environment variable that carries it.
	ClaudeOAuthTokenEnv      = "CLAUDE_CODE_OAUTH_TOKEN"
	maxClaudeOAuthTokenBytes = 4 << 10
)

// ErrClaudeOAuthTokenRefused reports an unsafe or malformed token file. Its text
// names neither the path nor the value, so it can cross the dispatch boundary.
var ErrClaudeOAuthTokenRefused = errors.New("Claude OAuth token file refused: it must be a regular file owned by the daemon user with mode 0600 holding one token")

// ClaudeOAuthTokenPath returns the token file location for dataDir.
func ClaudeOAuthTokenPath(dataDir string) string {
	return filepath.Join(dataDir, credentialsSubdir, ClaudeOAuthTokenFileName)
}

// ReadClaudeOAuthToken returns the trimmed token, or "" when dataDir is empty or
// the file does not exist. A file that exists but is unsafe or malformed is
// refused with ErrClaudeOAuthTokenRefused rather than silently ignored.
func ReadClaudeOAuthToken(dataDir string) (string, error) {
	if dataDir == "" {
		return "", nil
	}
	raw, err := readPrivateDaemonFile(ClaudeOAuthTokenPath(dataDir), maxClaudeOAuthTokenBytes)
	if err != nil || raw == nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", ErrClaudeOAuthTokenRefused
	}
	for _, r := range token {
		if r <= ' ' || r == 0x7f {
			return "", ErrClaudeOAuthTokenRefused
		}
	}
	return token, nil
}
