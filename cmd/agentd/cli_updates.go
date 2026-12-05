package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/danieliser/agentruntime/pkg/api"
	"github.com/danieliser/agentruntime/pkg/cliupdate"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/runtime"
)

const (
	minCLIUpdateInterval  = 5 * time.Minute
	cliUpdateStartDelay   = time.Minute
	cliUpdateRestoreLimit = 30 * time.Second
)

// configuredCLIUpdates reads the auto-update flags; the AGENTD_CLI_* variables
// override them, like the other AGENTD_* settings.
func configuredCLIUpdates(autoUpdate bool, pin string, interval time.Duration) (cliupdate.Options, error) {
	if raw := os.Getenv("AGENTD_CLI_AUTO_UPDATE"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			return cliupdate.Options{}, fmt.Errorf("AGENTD_CLI_AUTO_UPDATE must be a boolean")
		}
		autoUpdate = parsed
	}
	if raw := os.Getenv("AGENTD_CLI_PIN"); raw != "" {
		pin = raw
	}
	if raw := os.Getenv("AGENTD_CLI_UPDATE_INTERVAL"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return cliupdate.Options{}, fmt.Errorf("AGENTD_CLI_UPDATE_INTERVAL must be a duration")
		}
		interval = parsed
	}
	if interval < minCLIUpdateInterval {
		return cliupdate.Options{}, fmt.Errorf("CLI update interval must be at least %s", minCLIUpdateInterval)
	}
	all, pins, err := cliupdate.ParsePins(pin)
	if err != nil {
		return cliupdate.Options{}, err
	}
	return cliupdate.Options{AutoUpdate: autoUpdate && !all, Pinned: pins, Interval: interval, StartDelay: cliUpdateStartDelay}, nil
}

// startCLIUpdates re-applies earlier overlays and starts the background check.
// Without a Docker runtime there is nothing to update.
func startCLIUpdates(ctx context.Context, runtimes map[string]runtime.Runtime, dockerHost, dataDir string, store sessionImageLister, opts cliupdate.Options) *cliupdate.Updater {
	dockerRT, ok := runtimes["docker"].(*runtime.DockerRuntime)
	if !ok {
		return nil
	}
	opts.DataDir = dataDir
	opts.SessionImages = func(ctx context.Context) (map[string]bool, error) {
		return unfinishedSessionImages(ctx, store)
	}
	updater := cliupdate.New(dockerRT, cliupdate.DockerCLI{Host: dockerHost}, cliupdate.NPMRegistry{}, opts)
	restoreCtx, cancel := context.WithTimeout(ctx, cliUpdateRestoreLimit)
	defer cancel()
	if err := updater.Restore(restoreCtx); err != nil {
		log.Printf("cli update: %v", err)
	}
	if opts.AutoUpdate {
		pinned := "none"
		if len(opts.Pinned) > 0 {
			pinned = strings.Join(updater.Status().Pinned, ",")
		}
		log.Printf("cli auto-update enabled (every %s; pinned: %s)", opts.Interval, pinned)
	} else {
		log.Printf("cli auto-update off: images use the Dockerfile CLI versions")
	}
	go updater.Run(ctx)
	return updater
}

// sessionImageLister is the part of the durable store pruning reads.
type sessionImageLister interface {
	ListSessions(context.Context) ([]durable.Session, error)
	ListGenerations(context.Context, string) ([]durable.Generation, error)
}

// unfinishedSessionImages lists image references recorded by sessions that
// have not finished, so pruning never removes an image one could still need.
func unfinishedSessionImages(ctx context.Context, store sessionImageLister) (map[string]bool, error) {
	refs := map[string]bool{}
	if store == nil {
		return refs, nil
	}
	sessions, err := store.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	for _, session := range sessions {
		if session.State.Terminal() {
			continue
		}
		generations, err := store.ListGenerations(ctx, session.ID)
		if err != nil {
			return nil, err
		}
		for _, generation := range generations {
			if generation.ImageReference != "" {
				refs[generation.ImageReference] = true
			}
		}
	}
	return refs, nil
}

// cliUpdateStatus avoids handing the API a typed nil.
func cliUpdateStatus(updater *cliupdate.Updater) api.CLIUpdateStatus {
	if updater == nil {
		return nil
	}
	return updater
}
