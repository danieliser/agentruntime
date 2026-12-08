package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/session"
)

const purgeTimeout = 30 * time.Minute

// Purge statuses reported per session.
const (
	purgeStatusPurged     = "purged"
	purgeStatusWouldPurge = "would_purge"
	purgeStatusConflict   = "conflict"
	purgeStatusNotFound   = "not_found"
	purgeStatusFailed     = "failed"
)

type purgeRequest struct {
	IDs     []string `json:"ids"`
	Tag     string   `json:"tag"`
	Before  string   `json:"before"`
	DryRun  bool     `json:"dry_run"`
	Reclaim *bool    `json:"reclaim"`
}

// purgedPath is one file or directory, relative to the data directory.
type purgedPath struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

type purgeSessionReport struct {
	SessionID string                     `json:"session_id"`
	Status    string                     `json:"status"`
	Error     string                     `json:"error,omitempty"`
	Records   durable.PurgeCounts        `json:"records"`
	Files     []purgedPath               `json:"files"`
	Runtime   runtime.SessionPurgeReport `json:"runtime"`
	// DiscardMedia says the session's media was already deleted when it ended.
	DiscardMedia bool `json:"discard_media,omitempty"`
}

type purgeResponse struct {
	DryRun       bool                   `json:"dry_run"`
	Sessions     []purgeSessionReport   `json:"sessions"`
	Orphans      []purgedPath           `json:"orphans,omitempty"`
	Purged       int                    `json:"purged"`
	Conflicts    int                    `json:"conflicts"`
	NotFound     int                    `json:"not_found"`
	Failed       int                    `json:"failed"`
	FilesRemoved int                    `json:"files_removed"`
	BytesRemoved int64                  `json:"bytes_removed"`
	Reclaim      *durable.ReclaimReport `json:"reclaim,omitempty"`
	ReclaimError string                 `json:"reclaim_error,omitempty"`
}

// handleV1PurgeSession is DELETE /api/v1/sessions/:id[?dry_run=true][&reclaim=false].
func (s *Server) handleV1PurgeSession(c *gin.Context) {
	id := c.Param("id")
	if !safeSessionPathElement(id) {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "purge_session", "invalid session ID", nil))
		return
	}
	dryRun, err := optionalBoolQuery(c, "dry_run", false)
	if err != nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "purge_session", err.Error(), nil))
		return
	}
	reclaim, err := optionalBoolQuery(c, "reclaim", true)
	if err != nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "purge_session", err.Error(), nil))
		return
	}
	response, err := s.purgeSessions(c.Request.Context(), []string{id}, time.Time{}, dryRun, reclaim)
	if err != nil {
		writeDurableError(c, err)
		return
	}
	switch response.Sessions[0].Status {
	case purgeStatusNotFound:
		writeDurableError(c, durable.NewError(durable.CodeNotFound, "purge_session", "session not found", nil))
	case purgeStatusConflict:
		c.JSON(http.StatusConflict, gin.H{"error": apiErrorEnvelope{Code: durable.CodeInvalidState, Message: response.Sessions[0].Error}})
	case purgeStatusFailed:
		c.JSON(http.StatusInternalServerError, gin.H{"api_version": "v1", "data": response, "error": apiErrorEnvelope{Code: durable.CodeIndeterminate, Message: response.Sessions[0].Error}})
	default:
		c.JSON(http.StatusOK, gin.H{"api_version": "v1", "data": response})
	}
}

// handleV1PurgeSessions is POST /api/v1/sessions/purge with
// {"ids":[...]} or {"before":"RFC3339"}, plus optional dry_run and reclaim.
func (s *Server) handleV1PurgeSessions(c *gin.Context) {
	var request purgeRequest
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "purge_sessions", "invalid purge request", err))
		return
	}
	selectors := 0
	for _, selected := range []bool{len(request.IDs) > 0, request.Before != "", request.Tag != ""} {
		if selected {
			selectors++
		}
	}
	if selectors != 1 || (request.Tag != "" && !validPurgeTag(request.Tag)) {
		writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "purge_sessions", "give exactly one of ids, before, or a valid tag", nil))
		return
	}
	var before time.Time
	if request.Before != "" {
		parsed, err := time.Parse(time.RFC3339Nano, request.Before)
		if err != nil {
			writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "purge_sessions", "before must be an RFC 3339 time", nil))
			return
		}
		before = parsed
	}
	for _, id := range request.IDs {
		if !safeSessionPathElement(id) {
			writeDurableError(c, durable.NewError(durable.CodeInvalidArgument, "purge_sessions", "invalid session ID", nil))
			return
		}
	}
	reclaim := request.Reclaim == nil || *request.Reclaim
	response, err := s.purgeSelected(c.Request.Context(), request.IDs, before, request.Tag, nil, request.DryRun, reclaim)
	if err != nil {
		writeDurableError(c, err)
		return
	}
	status := http.StatusOK
	if response.Failed > 0 {
		status = http.StatusInternalServerError
	}
	c.JSON(status, gin.H{"api_version": "v1", "data": response})
}

func optionalBoolQuery(c *gin.Context, name string, fallback bool) (bool, error) {
	raw, ok := c.GetQuery(name)
	if !ok || raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean", name)
	}
	return value, nil
}

// purgeSessions purges explicit ids, or every terminal session last updated
// before the cutoff plus AgentD-made files no session record owns.
func (s *Server) purgeSessions(parent context.Context, ids []string, before time.Time, dryRun, reclaim bool) (purgeResponse, error) {
	return s.purgeSelected(parent, ids, before, "", nil, dryRun, reclaim)
}

func (s *Server) purgeSelected(parent context.Context, ids []string, before time.Time, tag string, retention *retentionRun, dryRun, reclaim bool) (purgeResponse, error) {
	const op = "purge_sessions"
	response := purgeResponse{DryRun: dryRun, Sessions: []purgeSessionReport{}}
	purger, ok := s.durableStore.(durable.SessionPurger)
	if s.durableStore == nil || !ok {
		return response, durable.NewError(durable.CodeIndeterminate, op, "durable store cannot purge sessions", nil)
	}
	ctx, cancel := context.WithTimeout(parent, purgeTimeout)
	defer cancel()
	s.purgeMu.Lock()
	defer s.purgeMu.Unlock()

	sessions, err := s.durableStore.ListSessions(ctx)
	if err != nil {
		return response, err
	}
	known := make(map[string]durable.Session, len(sessions))
	for _, stored := range sessions {
		known[stored.ID] = stored
	}
	if !before.IsZero() || tag != "" {
		for _, stored := range sessions {
			if stored.State.Terminal() && (tag == "" || matchesPurgeTag(stored, tag)) && (before.IsZero() || stored.UpdatedAt.Before(before)) {
				ids = append(ids, stored.ID)
			}
		}
	}
	ids = uniqueSorted(ids)
	targets := make(map[string]bool, len(ids))
	for _, id := range ids {
		targets[id] = true
	}
	if retention != nil {
		ids, err = s.retentionCandidates(ctx, sessions, retention)
		if err != nil {
			return response, err
		}
	}
	if retention != nil || tag != "" {
		// Selector-based cleanup leaves sources until their descendants are gone.
		targets = nil
	}
	resumedBy := resumedByOthers(sessions, targets)
	for _, live := range s.sessions.List() {
		// A live legacy session can resume from a durable one without a
		// durable record of its own.
		if live.VolumeName != "" && !targets[live.ID] {
			if root, ok := strings.CutPrefix(live.VolumeName, "agentruntime-vol-"); ok && resumedBy[root] == "" {
				resumedBy[root] = live.ID
			}
		}
	}
	chats, err := s.chatSessionIDs()
	if err != nil {
		return response, err
	}

	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return response, err
		}
		if retention != nil && !retention.shouldPurge(known[id]) {
			continue
		}
		var report purgeSessionReport
		switch {
		case resumedBy[id] != "":
			report = purgeSessionReport{SessionID: id, Files: []purgedPath{}, Status: purgeStatusConflict,
				Error: fmt.Sprintf("session %s resumes from this session; purge them together", resumedBy[id])}
		case chats[id]:
			report = purgeSessionReport{SessionID: id, Files: []purgedPath{}, Status: purgeStatusConflict,
				Error: "a named chat references this session; delete the chat first"}
		default:
			report = s.purgeOne(ctx, purger, id, dryRun)
		}
		response.add(report)
		if retention != nil {
			retention.record(report)
		}
	}
	if !before.IsZero() {
		orphans, err := s.purgeOrphans(known, before, dryRun)
		response.Orphans = orphans
		for _, orphan := range orphans {
			response.FilesRemoved++
			response.BytesRemoved += orphan.Bytes
		}
		if err != nil {
			response.Failed++
			log.Printf("purge: orphan cleanup failed: %v", err)
		}
	}
	if !dryRun && reclaim && response.Purged > 0 {
		if reclaimer, ok := s.durableStore.(durable.SpaceReclaimer); ok {
			result, err := reclaimer.ReclaimSpace(ctx, s.storeIdle(ctx))
			if err != nil {
				response.ReclaimError = err.Error()
			} else {
				response.Reclaim = &result
			}
		}
	}
	if !dryRun && (response.Purged > 0 || len(response.Orphans) > 0) {
		log.Printf("purge: %d sessions purged, %d files removed (%d bytes), %d conflicts, %d failed",
			response.Purged, response.FilesRemoved, response.BytesRemoved, response.Conflicts, response.Failed)
	}
	return response, nil
}

func (response *purgeResponse) add(report purgeSessionReport) {
	response.Sessions = append(response.Sessions, report)
	switch report.Status {
	case purgeStatusPurged, purgeStatusWouldPurge:
		response.Purged++
		for _, file := range report.Files {
			response.FilesRemoved++
			response.BytesRemoved += file.Bytes
		}
	case purgeStatusConflict:
		response.Conflicts++
	case purgeStatusNotFound:
		response.NotFound++
	case purgeStatusFailed:
		response.Failed++
	}
}

// purgeOne removes one terminal session's files and runtime objects first and
// its durable rows last, so a failed cleanup can be retried from the record.
func (s *Server) purgeOne(ctx context.Context, purger durable.SessionPurger, id string, dryRun bool) purgeSessionReport {
	report := purgeSessionReport{SessionID: id, Files: []purgedPath{}}
	if !safeSessionPathElement(id) {
		report.Status, report.Error = purgeStatusFailed, "invalid session ID"
		return report
	}
	unlock := s.sessionLocks.lock(id)
	defer unlock()
	stored, err := s.durableStore.GetSession(ctx, id)
	if durable.IsCode(err, durable.CodeNotFound) {
		report.Status = purgeStatusNotFound
		return report
	}
	if err != nil {
		report.Status, report.Error = purgeStatusFailed, err.Error()
		return report
	}
	report.DiscardMedia = discardsMedia(stored)
	if !stored.State.Terminal() || s.nativeSession(id) != nil || s.legacySessionLive(id) {
		report.Status, report.Error = purgeStatusConflict, "session is live; cancel or wait for it before purging"
		return report
	}
	counts, err := purger.PurgeSession(ctx, id, true)
	if err != nil {
		if durable.IsCode(err, durable.CodeInvalidState) {
			report.Status, report.Error = purgeStatusConflict, "session is live; cancel or wait for it before purging"
		} else {
			report.Status, report.Error = purgeStatusFailed, err.Error()
		}
		return report
	}
	report.Records = counts
	paths := s.sessionPurgePaths(id)
	for _, path := range paths {
		report.Files = append(report.Files, purgedPath{Path: s.relativeDataPath(path), Bytes: pathBytes(path)})
	}
	sessionRuntime := s.RuntimeFor(stored.Runtime)
	if sessionRuntime == nil {
		// Without the runtime its containers and volume cannot be found
		// again once the record is gone, so keep the record.
		report.Status, report.Error = purgeStatusFailed, fmt.Sprintf("runtime %q is not configured on this daemon; its containers and volumes cannot be removed", stored.Runtime)
		return report
	}
	runtimePurger, _ := sessionRuntime.(runtime.SessionStatePurger)
	if dryRun {
		if runtimePurger != nil {
			if planned, err := runtimePurger.PurgeSessionState(ctx, id, false, true); err == nil {
				report.Runtime = planned
			} else {
				report.Error = "runtime state not listed: " + err.Error()
			}
		}
		report.Status = purgeStatusWouldPurge
		return report
	}
	var failures []error
	if runtimePurger != nil {
		removed, err := runtimePurger.PurgeSessionState(ctx, id, false, false)
		report.Runtime = removed
		if err != nil {
			report.Status, report.Error = purgeStatusFailed, err.Error()
			return report
		}
	}
	if err := ctx.Err(); err != nil {
		report.Status, report.Error = purgeStatusFailed, err.Error()
		return report
	}
	for _, path := range paths {
		if err := os.RemoveAll(path); err != nil {
			failures = append(failures, fmt.Errorf("remove %s: %w", s.relativeDataPath(path), err))
		}
	}
	if len(failures) > 0 {
		report.Status, report.Error = purgeStatusFailed, errors.Join(failures...).Error()
		return report
	}
	counts, err = purger.PurgeSession(ctx, id, false)
	if err != nil {
		report.Status, report.Error = purgeStatusFailed, err.Error()
		return report
	}
	report.Records = counts
	report.Status = purgeStatusPurged
	s.forgetSession(id)
	log.Printf("[session %s] purged: %d events, %d files", id, counts.Events, len(report.Files))
	return report
}

func (s *Server) forgetSession(id string) {
	if s.eventBroker != nil {
		s.eventBroker.Forget(id)
	}
	s.activityTracker.Forget(id)
	if s.sessions != nil {
		s.sessions.Remove(id)
	}
	s.continuationMu.Lock()
	delete(s.continuationBoundaries, id)
	s.continuationMu.Unlock()
}

func (s *Server) legacySessionLive(id string) bool {
	if s.sessions == nil {
		return false
	}
	legacy := s.sessions.Get(id)
	if legacy == nil {
		return false
	}
	state := legacy.Snapshot().State
	return state == session.StatePending || state == session.StateRunning
}

// storeIdle reports whether no session is live, so a full rebuild of the
// database cannot block running work.
func (s *Server) storeIdle(ctx context.Context) bool {
	s.nativeMu.RLock()
	active := len(s.native)
	s.nativeMu.RUnlock()
	if active > 0 {
		return false
	}
	if s.sessions != nil {
		for _, legacy := range s.sessions.List() {
			if state := legacy.Snapshot().State; state == session.StatePending || state == session.StateRunning {
				return false
			}
		}
	}
	sessions, err := s.durableStore.ListSessions(ctx)
	if err != nil {
		return false
	}
	for _, stored := range sessions {
		if !stored.State.Terminal() {
			return false
		}
	}
	return true
}

// diagnosticDirs are the directories that may hold a session's diagnostic
// NDJSON files, including when diagnostic logging is now disabled.
func (s *Server) diagnosticDirs() []string {
	dirs := []string{filepath.Join(s.dataDir, "logs")}
	if s.logDir != "" && filepath.Clean(s.logDir) != filepath.Clean(dirs[0]) {
		dirs = append(dirs, s.logDir)
	}
	return dirs
}

// sessionPurgePaths lists every existing file and directory AgentD keeps for
// one session. Names derive from the session ID and AgentD's own layout.
func (s *Server) sessionPurgePaths(id string) []string {
	var paths []string
	sessionDir := mediaredact.SessionDir(s.dataDir, id)
	if _, err := os.Lstat(sessionDir); err == nil {
		paths = append(paths, sessionDir)
	}
	for _, dir := range s.diagnosticDirs() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() && sessionLogFileOwner(entry.Name()) == id {
				paths = append(paths, filepath.Join(dir, entry.Name()))
			}
		}
	}
	for _, home := range providerHomeDirs(s.dataDir, id) {
		if _, err := os.Lstat(home); err == nil {
			paths = append(paths, home)
		}
	}
	pluginRoot := filepath.Join(s.dataDir, "plugins")
	if plugins, err := os.ReadDir(pluginRoot); err == nil {
		for _, plugin := range plugins {
			if !plugin.IsDir() {
				continue
			}
			checkpoint := filepath.Join(pluginRoot, plugin.Name(), "checkpoints", id+".json")
			if info, err := os.Lstat(checkpoint); err == nil && info.Mode().IsRegular() {
				paths = append(paths, checkpoint)
			}
		}
	}
	if s.resumeStates != nil {
		paths = append(paths, s.resumeStates.sessionFiles(id)...)
	}
	return paths
}

// sessionLogFileOwner returns the session ID a diagnostic file belongs to
// (<id>.ndjson, <id>.jsonl, <id>.g<N>.ndjson, <id>.egress.ndjson), or "".
func sessionLogFileOwner(name string) string {
	id, rest, ok := strings.Cut(name, ".")
	if !ok || !safeSessionPathElement(id) {
		return ""
	}
	switch rest {
	case "ndjson", "jsonl", "egress.ndjson":
		return id
	}
	if generation, ok := strings.CutSuffix(rest, ".ndjson"); ok && strings.HasPrefix(generation, "g") {
		if _, err := strconv.ParseUint(generation[1:], 10, 32); err == nil {
			return id
		}
	}
	return ""
}

// purgeOrphans removes diagnostic logs and provider homes older than before
// whose session has no durable record, is not live and no chat references.
func (s *Server) purgeOrphans(known map[string]durable.Session, before time.Time, dryRun bool) ([]purgedPath, error) {
	referenced, err := s.chatSessionIDs()
	if err != nil {
		return nil, err
	}
	orphan := func(id string, modified time.Time) bool {
		if id == "" || !modified.Before(before) || referenced[id] || s.nativeSession(id) != nil || s.legacySessionLive(id) {
			return false
		}
		_, recorded := known[id]
		return !recorded
	}
	var candidates []string
	for _, dir := range s.diagnosticDirs() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil || !entry.Type().IsRegular() {
				continue
			}
			if orphan(sessionLogFileOwner(entry.Name()), info.ModTime()) {
				candidates = append(candidates, filepath.Join(dir, entry.Name()))
			}
		}
	}
	for _, root := range []string{"claude-sessions", "codex-sessions"} {
		entries, err := os.ReadDir(filepath.Join(s.dataDir, root))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil || !entry.IsDir() || !safeSessionPathElement(entry.Name()) {
				continue
			}
			if orphan(entry.Name(), info.ModTime()) {
				candidates = append(candidates, filepath.Join(s.dataDir, root, entry.Name()))
			}
		}
	}
	removed := make([]purgedPath, 0, len(candidates))
	var failures []error
	for _, path := range candidates {
		item := purgedPath{Path: s.relativeDataPath(path), Bytes: pathBytes(path)}
		if !dryRun {
			if err := os.RemoveAll(path); err != nil {
				failures = append(failures, fmt.Errorf("remove %s: %w", item.Path, err))
				continue
			}
		}
		removed = append(removed, item)
	}
	return removed, errors.Join(failures...)
}

func (s *Server) chatSessionIDs() (map[string]bool, error) {
	referenced := make(map[string]bool)
	if s.chatRegistry == nil {
		return referenced, nil
	}
	chats, err := s.chatRegistry.List()
	if err != nil {
		return nil, durable.NewError(durable.CodeIndeterminate, "purge_sessions", "cannot read protected named chat sessions", err)
	}
	for _, record := range chats {
		referenced[record.CurrentSession] = true
		for _, id := range record.SessionChain {
			referenced[id] = true
		}
	}
	return referenced, nil
}

// resumedByOthers maps every session that a session outside targets resumes
// from (directly or through its resume_session ancestors) to that session.
// Resumed sessions share their lineage root's volume and find it through
// these records, so an ancestor is purged only together with its descendants.
func resumedByOthers(sessions []durable.Session, targets map[string]bool) map[string]string {
	parents := make(map[string]string, len(sessions))
	for _, stored := range sessions {
		var manifest struct {
			ResumeSession string `json:"resume_session"`
		}
		if json.Unmarshal(stored.RequestManifest, &manifest) == nil && manifest.ResumeSession != "" {
			parents[stored.ID] = manifest.ResumeSession
		}
	}
	resumedBy := make(map[string]string)
	for _, stored := range sessions {
		if targets[stored.ID] {
			continue
		}
		current := stored.ID
		for depth := 0; depth < 64; depth++ {
			parent, ok := parents[current]
			if !ok {
				break
			}
			if resumedBy[parent] == "" {
				resumedBy[parent] = stored.ID
			}
			current = parent
		}
	}
	return resumedBy
}

func (s *Server) relativeDataPath(path string) string {
	if relative, err := filepath.Rel(s.dataDir, path); err == nil && !strings.HasPrefix(relative, "..") {
		return filepath.ToSlash(relative)
	}
	return filepath.Base(path)
}

// pathBytes is the total size of regular files at path, without following
// symlinks.
func pathBytes(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]bool, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

// holdResumeSource keeps a purge from removing the session (and lineage
// volume) a spawn resumes from until the new session is recorded, so the
// purge's view of which sessions are still resumed stays exact.
func (s *Server) holdResumeSource(resumeSession string) func() {
	if resumeSession == "" {
		return func() {}
	}
	s.purgeMu.RLock()
	return s.purgeMu.RUnlock
}
