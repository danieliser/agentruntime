//go:build !unix

package main

// lockDataDir is a no-op where advisory file locks are unavailable; the
// SQLite exclusivity check still guards offline maintenance.
func lockDataDir(string, bool) (func(), error) { return func() {}, nil }
