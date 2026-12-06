package api

import (
	"context"
	"log"
	"sort"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
)

type RetentionConfig struct {
	MaxAge   time.Duration
	MaxBytes int64
	Interval time.Duration
	DryRun   bool
}

const DefaultRetentionInterval = time.Hour

type retentionRun struct {
	RetentionConfig
	now        time.Time
	totalBytes int64
	bytesByID  map[string]int64
}

func (run *retentionRun) shouldPurge(stored durable.Session) bool {
	return (run.MaxAge > 0 && !stored.UpdatedAt.After(run.now.Add(-run.MaxAge))) ||
		(run.MaxBytes > 0 && run.totalBytes > run.MaxBytes)
}

func (run *retentionRun) record(report purgeSessionReport) {
	switch report.Status {
	case purgeStatusPurged, purgeStatusWouldPurge:
		run.totalBytes -= run.bytesByID[report.SessionID]
		if run.DryRun {
			log.Printf("retention: would purge session %s (%d measured bytes)", report.SessionID, run.bytesByID[report.SessionID])
		}
	case purgeStatusFailed:
		log.Printf("retention: session %s: %s", report.SessionID, report.Error)
	}
}

func (s *Server) retentionCandidates(ctx context.Context, sessions []durable.Session, run *retentionRun) ([]string, error) {
	run.bytesByID = make(map[string]int64)
	if run.MaxBytes > 0 {
		sizer, ok := s.durableStore.(durable.SessionStorageSizer)
		if !ok {
			return nil, durable.NewError(durable.CodeInvalidState, "retention", "store cannot measure session sizes", nil)
		}
		sizes, err := sizer.FinishedSessionStorage(ctx)
		if err != nil {
			return nil, err
		}
		run.bytesByID = sizes
	}
	var finished []durable.Session
	for _, stored := range sessions {
		if !stored.State.Terminal() || !safeSessionPathElement(stored.ID) || s.nativeSession(stored.ID) != nil || s.legacySessionLive(stored.ID) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		finished = append(finished, stored)
		for _, file := range s.sessionPurgePaths(stored.ID) {
			run.bytesByID[stored.ID] += pathBytes(file)
		}
		run.totalBytes += run.bytesByID[stored.ID]
	}
	sort.Slice(finished, func(i, j int) bool {
		if finished[i].UpdatedAt.Equal(finished[j].UpdatedAt) {
			return finished[i].ID < finished[j].ID
		}
		return finished[i].UpdatedAt.Before(finished[j].UpdatedAt)
	})
	ids := make([]string, 0, len(finished))
	for _, stored := range finished {
		ids = append(ids, stored.ID)
	}
	return ids, nil
}

func (s *Server) runRetention(ctx context.Context, config RetentionConfig, now time.Time) (purgeResponse, error) {
	if config.MaxAge <= 0 && config.MaxBytes <= 0 {
		return purgeResponse{DryRun: config.DryRun}, nil
	}
	run := &retentionRun{RetentionConfig: config, now: now}
	return s.purgeSelected(ctx, nil, time.Time{}, "", run, config.DryRun, false)
}

// StartRetention runs periodic cleanup until ctx is canceled. The returned
// stop function cancels and joins the worker before the store is closed.
func (s *Server) StartRetention(ctx context.Context, config RetentionConfig) func() {
	if config.MaxAge <= 0 && config.MaxBytes <= 0 {
		return func() {}
	}
	if config.Interval <= 0 {
		config.Interval = DefaultRetentionInterval
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(config.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if _, err := s.runRetention(ctx, config, now); err != nil && ctx.Err() == nil {
					log.Printf("retention: %v", err)
				}
			}
		}
	}()
	return func() { cancel(); <-done }
}
