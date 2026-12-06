//go:build unix

package api

import (
	"os"
	"syscall"
)

const sessionFileNonblock = syscall.O_NONBLOCK

// Multiple hard links can make a path inside outputs refer to files owned by
// the daemon outside outputs. Only publish ordinary, singly named files.
func singlyLinked(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}
