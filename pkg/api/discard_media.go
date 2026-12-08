package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
	"github.com/danieliser/agentruntime/pkg/runtime"
)

// discard_media: a session's media is usable while it runs and deleted from
// everything AgentD owns when it ends. Stored events and logs already carry
// discarded markers (see eventstream), so what is left to delete is the media
// directory, media in outputs, and the provider's own state.

// discardMarkerName records the last generation whose cleanup finished.
const discardMarkerName = "media-discarded"

func discardsMedia(stored durable.Session) bool {
	var manifest struct {
		DiscardMedia bool `json:"discard_media"`
	}
	return json.Unmarshal(stored.RequestManifest, &manifest) == nil && manifest.DiscardMedia
}

func (s *Server) validateDiscardMedia(ctx context.Context, request SessionRequest, runtimeName string) error {
	const op = "validate_discard_media"
	invalid := func(message string) error { return durable.NewError(durable.CodeInvalidArgument, op, message, nil) }
	if !request.DiscardMedia {
		if request.ResumeSession == "" {
			return nil
		}
		// A new session would share the source's provider state, which the
		// source's next cleanup rewrites.
		source, err := s.durableStore.GetSession(ctx, request.ResumeSession)
		if err == nil && discardsMedia(source) {
			return invalid("a discard_media session cannot be resumed into a new session; send it a prompt instead")
		}
		if err != nil && !durable.IsCode(err, durable.CodeNotFound) {
			return err
		}
		return nil
	}
	switch {
	case !nativeV1Agent(request.Agent):
		return invalid("discard_media requires a claude or codex session")
	case runtimeName == "local":
		return invalid("discard_media requires the docker runtime: local providers write transcripts AgentD does not own")
	case request.ResumeSession != "" || request.ResumeStateID != "":
		return invalid("discard_media applies to a new session and cannot be combined with resume_session or resume_state_id")
	}
	return nil
}

func (s *Server) discardMarker(id string) string {
	return filepath.Join(mediaredact.SessionDir(s.dataDir, id), discardMarkerName)
}

// discardSessionFiles deletes the host-side media of a session whose provider
// has stopped. It reports whether everything was removed.
func (s *Server) discardSessionFiles(stored durable.Session) bool {
	if !discardsMedia(stored) || s.dataDir == "" || !safeSessionPathElement(stored.ID) {
		return true
	}
	ok := true
	fail := func(what string, err error) {
		if err != nil {
			ok = false
			log.Printf("[session %s] discard media: %s: %v", stored.ID, what, err)
		}
	}
	dir := mediaredact.SessionDir(s.dataDir, stored.ID)
	fail("remove media", os.RemoveAll(filepath.Join(dir, "media")))
	_, err := mediaredact.RedactTree(filepath.Join(dir, "outputs"), mediaredact.ModeTranscript, true)
	fail("clean outputs", err)
	for _, home := range providerHomeDirs(s.dataDir, stored.ID) {
		_, err := mediaredact.RedactTree(home, mediaredact.ModeTranscript, true)
		if err == nil {
			err = removeProviderDatabases(home)
		}
		if err != nil {
			// A home that cannot be cleaned is removed, at the cost of resume.
			log.Printf("[session %s] discard media: removing provider home that could not be cleaned: %v", stored.ID, err)
			fail("remove provider home", os.RemoveAll(home))
		}
	}
	return ok
}

// removeProviderDatabases deletes the provider's SQLite indexes and logs, which
// cannot be redacted in place and are rebuilt from the transcripts.
func removeProviderDatabases(home string) error {
	entries, err := os.ReadDir(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.Contains(entry.Name(), ".sqlite") {
			failures = append(failures, os.Remove(filepath.Join(home, entry.Name())))
		}
	}
	return errors.Join(failures...)
}

// finishMediaDiscard scrubs the Docker provider-state volume, which needs the
// session's container gone, and records success so a restart does not repeat it.
func (s *Server) finishMediaDiscard(stored durable.Session, filesDiscarded bool) {
	if !discardsMedia(stored) || s.dataDir == "" || !safeSessionPathElement(stored.ID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := s.scrubProviderVolume(ctx, stored); err != nil {
		log.Printf("[session %s] discard media: provider state volume: %v", stored.ID, err)
		return
	}
	if !filesDiscarded {
		return
	}
	latest, err := s.durableStore.GetSession(ctx, stored.ID)
	if err == nil {
		marker := s.discardMarker(stored.ID)
		if err = os.MkdirAll(filepath.Dir(marker), 0o700); err == nil {
			err = os.WriteFile(marker, []byte(strconv.FormatInt(latest.ActiveGeneration, 10)), 0o600)
		}
	}
	if err != nil {
		log.Printf("[session %s] discard media: record cleanup: %v", stored.ID, err)
	}
}

// scrubProviderVolume rewrites the session's provider-state volume with
// resumable text placeholders in place of media. Only the filtered archive
// touches disk. A volume that cannot be filtered is removed.
func (s *Server) scrubProviderVolume(ctx context.Context, stored durable.Session) error {
	if stored.Runtime != "docker" {
		return nil
	}
	root, persisted, err := s.durableProviderStateRoot(ctx, stored)
	if err != nil || !persisted {
		return err
	}
	driver, ok := s.RuntimeFor(stored.Runtime).(runtime.PortableProviderState)
	if !ok {
		return errors.New("runtime cannot rewrite provider state")
	}
	volume := "agentruntime-vol-" + root
	spool, err := os.CreateTemp(s.dataDir, ".discard-media-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = spool.Close()
		_ = os.Remove(spool.Name())
	}()
	export := redactingTarExporter(func(ctx context.Context, writer io.Writer) error {
		return driver.ExportProviderState(ctx, stored.Agent, volume, writer)
	})
	if err := export(ctx, spool); err != nil {
		if errors.Is(err, runtime.ErrProviderStateMissing) {
			return nil // the session ended before its volume was created
		}
		return errors.Join(err, driver.RemoveProviderState(ctx, volume))
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := driver.RemoveProviderState(ctx, volume); err != nil {
		return err
	}
	return driver.ImportProviderState(ctx, stored.Agent, volume, spool)
}

// sweepDiscardedMedia finishes cleanups a stopped daemon left undone: sessions
// that ended, or whose provider was lost, without a matching marker.
func (s *Server) sweepDiscardedMedia(ctx context.Context) {
	if s.durableStore == nil || s.dataDir == "" {
		return
	}
	sessions, err := s.durableStore.ListSessions(ctx)
	if err != nil {
		log.Printf("discard media sweep: %v", err)
		return
	}
	for _, stored := range sessions {
		if !discardsMedia(stored) {
			continue
		}
		if !stored.State.Terminal() {
			generation, err := s.durableStore.GetGeneration(ctx, stored.ID, stored.ActiveGeneration)
			if err != nil || generation.State != durable.GenerationLost {
				continue
			}
		}
		done, err := os.ReadFile(s.discardMarker(stored.ID))
		if err == nil && string(done) == strconv.FormatInt(stored.ActiveGeneration, 10) {
			continue
		}
		filesDiscarded := s.discardSessionFiles(stored)
		s.releaseTerminalContainer(stored)
		s.finishMediaDiscard(stored, filesDiscarded)
	}
}
