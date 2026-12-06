//go:build !unix

package api

import "os"

const sessionFileNonblock = 0

func singlyLinked(os.FileInfo) bool { return true }
