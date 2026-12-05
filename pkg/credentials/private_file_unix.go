//go:build unix

package credentials

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
)

// daemonUID is the owner a private daemon file must have. Tests replace it to
// prove foreign ownership is refused without needing root to chown.
var daemonUID = os.Geteuid

// readPrivateDaemonFile returns nil, nil when path does not exist. Otherwise it
// opens without following a final symlink and checks the opened file itself, so
// a swap between the check and the read cannot redirect it.
func readPrivateDaemonFile(path string, maxBytes int) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, ErrClaudeOAuthTokenRefused
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, ErrClaudeOAuthTokenRefused
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != daemonUID() {
		return nil, ErrClaudeOAuthTokenRefused
	}
	raw, err := io.ReadAll(io.LimitReader(file, int64(maxBytes)+1))
	if err != nil || len(raw) > maxBytes {
		return nil, ErrClaudeOAuthTokenRefused
	}
	return raw, nil
}
