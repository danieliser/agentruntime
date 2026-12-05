//go:build !unix

package credentials

import (
	"errors"
	"io/fs"
	"os"
)

// readPrivateDaemonFile cannot prove ownership and mode on this platform, so an
// existing file is refused instead of trusted.
func readPrivateDaemonFile(path string, _ int) ([]byte, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return nil, ErrClaudeOAuthTokenRefused
}
