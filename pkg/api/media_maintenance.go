package api

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
)

// MediaMaintenanceReport describes a rewrite of data written before media
// redaction existed (agentd -redact-existing-media).
type MediaMaintenanceReport struct {
	Database      durable.StoredMediaReport `json:"database"`
	Logs          mediaredact.FileReport    `json:"logs"`
	ProviderHomes mediaredact.FileReport    `json:"provider_homes"`
	ResumeStates  mediaredact.FileReport    `json:"resume_states"`
	Reclaim       *durable.ReclaimReport    `json:"reclaim,omitempty"`
	// NotChanged lists places that may still hold media and that this
	// command does not rewrite: database snapshots under backups/ and
	// Docker provider-state volumes. Purge the sessions or remove them.
	NotChanged []string `json:"not_changed"`
}

// RedactExistingMedia rewrites media already stored under dataDir into marker
// form: event rows, diagnostic logs, provider transcripts (to resumable
// placeholders, removing media files) and portable resume bundles, then
// rebuilds the database to release the space. Run it only while AgentD is
// stopped; callers must prove that first.
func RedactExistingMedia(ctx context.Context, dataDir string, store durable.Store) (MediaMaintenanceReport, error) {
	report := MediaMaintenanceReport{NotChanged: []string{}}
	rewriter, ok := store.(durable.MediaRewriter)
	if !ok {
		return report, errors.New("durable store cannot rewrite stored media")
	}
	var err error
	report.Database, err = rewriter.RewriteStoredMedia(ctx, func(data []byte) ([]byte, int) {
		return mediaredact.Redact(data, mediaredact.ModeRecord)
	})
	if err != nil {
		return report, err
	}
	logDir := filepath.Join(dataDir, "logs")
	err = filepath.WalkDir(logDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if entry.Type().IsRegular() && mediaredact.IsRecordFile(entry.Name()) {
			fileReport, err := mediaredact.RewriteFile(path, mediaredact.ModeRecord)
			report.Logs.Add(fileReport)
			return err
		}
		return nil
	})
	if err != nil {
		return report, err
	}
	for _, root := range []string{"claude-sessions", "codex-sessions"} {
		homeReport, err := mediaredact.RedactTree(filepath.Join(dataDir, root), mediaredact.ModeTranscript, true)
		report.ProviderHomes.Add(homeReport)
		if err != nil {
			return report, err
		}
	}
	report.ResumeStates, err = newResumeStateStore(filepath.Join(dataDir, "resume-states")).RedactMedia(ctx)
	if err != nil {
		return report, err
	}
	if reclaimer, ok := store.(durable.SpaceReclaimer); ok {
		result, err := reclaimer.ReclaimSpace(ctx, true)
		if err != nil {
			return report, err
		}
		report.Reclaim = &result
	}
	if entries, err := os.ReadDir(filepath.Join(dataDir, "backups")); err == nil {
		for _, entry := range entries {
			report.NotChanged = append(report.NotChanged, filepath.ToSlash(filepath.Join("backups", entry.Name())))
		}
	}
	report.NotChanged = append(report.NotChanged, "docker volumes agentruntime-vol-* (provider state of persist_session sessions)")
	return report, nil
}
