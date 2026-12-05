package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ErrDatabaseInUse means another process (normally a running AgentD) has the
// database open.
var ErrDatabaseInUse = errors.New("the AgentD database is open in another process; stop agentd first")

// CheckExclusive proves no other process has the database at path open. It
// briefly switches the journal out of WAL, which SQLite refuses while any
// other connection exists, and leaves the schema untouched. A missing
// database is not an error.
func CheckExclusive(ctx context.Context, path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(absolute); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	location := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
	query := location.Query()
	query.Add("_pragma", "busy_timeout(1000)")
	location.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", location.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = DELETE").Scan(&mode); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "locked") || strings.Contains(strings.ToLower(err.Error()), "busy") {
			return ErrDatabaseInUse
		}
		return fmt.Errorf("check exclusive database access: %w", err)
	}
	if !strings.EqualFold(mode, "delete") {
		return ErrDatabaseInUse
	}
	return nil
}
