package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestCheckExclusiveRefusesWhileStoreIsOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agentd.sqlite")
	if err := CheckExclusive(ctx, path); err != nil {
		t.Fatalf("missing database: %v", err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	createTestHistory(t, ctx, store, "exclusive", 1)
	if err := CheckExclusive(ctx, path); !errors.Is(err, ErrDatabaseInUse) {
		t.Fatalf("open store check = %v, want ErrDatabaseInUse", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := CheckExclusive(ctx, path); err != nil {
		t.Fatalf("closed store check: %v", err)
	}
	reopened := openTestStore(t, path)
	if _, err := reopened.GetSession(ctx, "exclusive"); err != nil {
		t.Fatalf("store after check: %v", err)
	}
}
