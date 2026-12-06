package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	agentclient "github.com/danieliser/agentruntime/pkg/client"
)

// purgeTimeout covers container and volume removal plus a database VACUUM.
const purgeTimeout = 15 * time.Minute

// cmdPurge removes every stored trace of terminal sessions:
//
//	agentctl purge ID... [--dry-run] [--no-reclaim]
//	agentctl purge --before TIME [--dry-run] [--no-reclaim]
//
// TIME is RFC 3339, a date (YYYY-MM-DD, UTC midnight) or an age such as
// 72h or 7d. Live sessions are refused and reported, never stopped.
func cmdPurge(ctx *Context, args []string) error {
	request, err := parsePurgeArgs(args, time.Now())
	if err != nil {
		return err
	}
	client := agentclient.NewAuthenticated(ctx.Config.URL, ctx.Config.Token)
	client.HTTPClient = &http.Client{Timeout: purgeTimeout}
	report, err := client.PurgeSessions(context.Background(), request)
	if report == nil {
		return ctx.API.safeError(err)
	}
	if writeErr := WriteOutput(ctx.Out, ctx.Config, report, purgeSummary(report)); writeErr != nil {
		return writeErr
	}
	switch {
	case err != nil || report.Failed > 0:
		return errors.Join(ErrAPI, fmt.Errorf("purge failed for %d session(s)", report.Failed))
	case report.Conflicts > 0:
		return errors.Join(ErrAPI, fmt.Errorf("%d session(s) are live; cancel or wait for them first", report.Conflicts))
	case report.NotFound > 0:
		return errors.Join(ErrNotFound, fmt.Errorf("%d session(s) not found", report.NotFound))
	}
	return nil
}

func parsePurgeArgs(args []string, now time.Time) (agentclient.PurgeRequest, error) {
	var request agentclient.PurgeRequest
	usage := fmt.Errorf("%w: purge ID... | --before TIME | --tag TAG [--dry-run] [--no-reclaim]", ErrUsage)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch {
		case arg == "--":
			request.IDs = append(request.IDs, args[i+1:]...)
			i = len(args)
		case !strings.HasPrefix(arg, "-"):
			request.IDs = append(request.IDs, arg)
		case name == "dry-run" && !hasValue:
			request.DryRun = true
		case name == "no-reclaim" && !hasValue:
			off := false
			request.Reclaim = &off
		case name == "tag":
			if !hasValue {
				i++
				if i >= len(args) {
					return request, usage
				}
				value = args[i]
			}
			key, tagValue, exact := strings.Cut(value, "=")
			if request.Tag != "" || key == "" || strings.TrimSpace(key) != key || strings.HasPrefix(key, "-") || (exact && tagValue == "") {
				return request, usage
			}
			request.Tag = value
		case name == "before":
			if !hasValue {
				i++
				if i >= len(args) {
					return request, usage
				}
				value = args[i]
			}
			if request.Before != nil {
				return request, usage
			}
			cutoff, err := parsePurgeCutoff(value, now)
			if err != nil {
				return request, fmt.Errorf("%w: --before: %v", ErrUsage, err)
			}
			request.Before = &cutoff
		default:
			return request, fmt.Errorf("%w: purge: unknown flag %s", ErrUsage, arg)
		}
	}
	selectors := 0
	for _, selected := range []bool{len(request.IDs) > 0, request.Before != nil, request.Tag != ""} {
		if selected {
			selectors++
		}
	}
	if selectors != 1 {
		return request, usage
	}
	for _, id := range request.IDs {
		if strings.TrimSpace(id) == "" {
			return request, usage
		}
	}
	return request, nil
}

func parsePurgeCutoff(value string, now time.Time) (time.Time, error) {
	if cutoff, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return cutoff.UTC(), nil
	}
	if cutoff, err := time.Parse("2006-01-02", value); err == nil {
		return cutoff.UTC(), nil
	}
	if days, ok := strings.CutSuffix(value, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n >= 0 {
			return now.Add(-time.Duration(n) * 24 * time.Hour).UTC(), nil
		}
	}
	if age, err := time.ParseDuration(value); err == nil && age >= 0 {
		return now.Add(-age).UTC(), nil
	}
	return time.Time{}, fmt.Errorf("%q is not an RFC 3339 time, a date or an age such as 72h or 7d", value)
}

func purgeSummary(report *agentclient.PurgeReport) string {
	var b strings.Builder
	verb := "purged"
	if report.DryRun {
		verb = "would purge"
	}
	for _, session := range report.Sessions {
		line := fmt.Sprintf("%s %s", session.SessionID, session.Status)
		if session.Status == "purged" || session.Status == "would_purge" {
			line += fmt.Sprintf(" (%d events, %d files", session.Records.Events, len(session.Files))
			if n := len(session.Runtime.Containers) + len(session.Runtime.Volumes); n > 0 {
				line += fmt.Sprintf(", %d docker objects", n)
			}
			line += ")"
		}
		if session.Error != "" {
			line += ": " + session.Error
		}
		b.WriteString(line + "\n")
	}
	if len(report.Orphans) > 0 {
		fmt.Fprintf(&b, "%d orphaned files\n", len(report.Orphans))
	}
	count := report.Purged
	fmt.Fprintf(&b, "%s %d session(s), %d files, %d bytes", verb, count, report.FilesRemoved, report.BytesRemoved)
	if report.Conflicts+report.NotFound+report.Failed > 0 {
		fmt.Fprintf(&b, "; %d live, %d not found, %d failed", report.Conflicts, report.NotFound, report.Failed)
	}
	if report.Reclaim != nil {
		fmt.Fprintf(&b, "; database %s %d -> %d bytes", report.Reclaim.Mode, report.Reclaim.BytesBefore, report.Reclaim.BytesAfter)
	}
	if report.ReclaimError != "" {
		b.WriteString("; reclaim failed: " + report.ReclaimError)
	}
	return b.String()
}
