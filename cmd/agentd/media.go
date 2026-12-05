package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/danieliser/agentruntime/pkg/api"
	durablesqlite "github.com/danieliser/agentruntime/pkg/durable/sqlite"
)

// configuredRedactMedia applies AGENTD_REDACT_MEDIA over the flag.
func configuredRedactMedia(flagValue bool) (bool, error) {
	raw := os.Getenv("AGENTD_REDACT_MEDIA")
	if raw == "" {
		return flagValue, nil
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("AGENTD_REDACT_MEDIA must be a boolean")
	}
	return parsed, nil
}

// runRedactExistingMedia rewrites media stored before 2.6.4. It refuses to
// run while any agentd process uses the data directory.
func runRedactExistingMedia(dataDir string, out io.Writer) error {
	unlock, err := lockDataDir(dataDir, true)
	if err != nil {
		return fmt.Errorf("stop agentd before -redact-existing-media: %w", err)
	}
	defer unlock()
	ctx := context.Background()
	databasePath := filepath.Join(dataDir, "agentd.sqlite")
	if err := durablesqlite.CheckExclusive(ctx, databasePath); err != nil {
		return err
	}
	store, err := durablesqlite.Open(databasePath)
	if err != nil {
		return fmt.Errorf("open durable store: %w", err)
	}
	report, runErr := api.RedactExistingMedia(ctx, dataDir, store)
	closeErr := store.Close()
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return err
	}
	if runErr != nil {
		return runErr
	}
	return closeErr
}
