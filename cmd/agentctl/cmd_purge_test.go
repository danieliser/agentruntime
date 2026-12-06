package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParsePurgeArgs(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	request, err := parsePurgeArgs([]string{"a", "--dry-run", "b", "--no-reclaim"}, now)
	if err != nil || strings.Join(request.IDs, ",") != "a,b" || !request.DryRun || request.Reclaim == nil || *request.Reclaim {
		t.Fatalf("ids = %+v, %v", request, err)
	}
	for value, want := range map[string]time.Time{
		"2026-11-01T00:00:00Z": time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		"2026-11-01":           time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		"7d":                   now.Add(-7 * 24 * time.Hour),
		"36h":                  now.Add(-36 * time.Hour),
	} {
		request, err := parsePurgeArgs([]string{"--before", value}, now)
		if err != nil || request.Before == nil || !request.Before.Equal(want) || len(request.IDs) != 0 {
			t.Fatalf("--before %s = %+v, %v", value, request, err)
		}
	}
	if request, err := parsePurgeArgs([]string{"--before=7d"}, now); err != nil || request.Before == nil {
		t.Fatalf("--before=7d = %+v, %v", request, err)
	}
	if request, err := parsePurgeArgs([]string{"--tag=project=demo", "--dry-run"}, now); err != nil || request.Tag != "project=demo" || !request.DryRun {
		t.Fatalf("tag = %+v, %v", request, err)
	}
	for _, args := range [][]string{{"a", "--tag", "demo"}, {"--tag", "demo", "--before", "7d"}, {}, {"--dry-run"}, {"a", "--before", "7d"}, {"--before"}, {"--before", "soon"}, {"a", "--force-all"}, {"--before", "7d", "--before", "8d"}} {
		if _, err := parsePurgeArgs(args, now); !errors.Is(err, ErrUsage) {
			t.Fatalf("%q accepted: %v", args, err)
		}
	}
}

func TestPurgeCommandPostsAndReportsConflicts(t *testing.T) {
	var got map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/sessions/purge" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"api_version":"v1","data":{"dry_run":true,"purged":1,"conflicts":1,"files_removed":2,"bytes_removed":10,
			"sessions":[{"session_id":"done","status":"would_purge","records":{"events":4},"files":[{"path":"logs/done.ndjson","bytes":10}],"runtime":{}},
			{"session_id":"live","status":"conflict","error":"session is live","records":{},"files":null,"runtime":{}}]}}`))
	}))
	defer ts.Close()
	ctx, out := commandContext(ts, false)
	err := cmdPurge(ctx, []string{"done", "live", "--dry-run"})
	if ExitCode(err) != ExitAPI {
		t.Fatalf("exit = %d (%v)", ExitCode(err), err)
	}
	if got["dry_run"] != true || len(got["ids"].([]any)) != 2 {
		t.Fatalf("body = %v", got)
	}
	text := out.String()
	if !strings.Contains(text, "done would_purge (4 events, 1 files)") || !strings.Contains(text, "live conflict: session is live") || !strings.Contains(text, "would purge 1 session(s)") {
		t.Fatalf("output = %s", text)
	}
}

func TestPurgeCommandSucceedsAndMapsServerFailures(t *testing.T) {
	status := http.StatusOK
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		switch status {
		case http.StatusOK:
			_, _ = w.Write([]byte(`{"data":{"purged":1,"sessions":[{"session_id":"s","status":"purged","records":{"events":1},"files":[],"runtime":{}}],"reclaim":{"mode":"vacuum","bytes_before":10,"bytes_after":5}}}`))
		case http.StatusInternalServerError:
			_, _ = w.Write([]byte(`{"data":{"failed":1,"sessions":[{"session_id":"s","status":"failed","error":"disk","records":{},"files":[],"runtime":{}}]}}`))
		default:
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		}
	}))
	defer ts.Close()
	ctx, out := commandContext(ts, true)
	if err := cmdPurge(ctx, []string{"--before", "2026-01-01"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"mode":"vacuum"`) {
		t.Fatalf("json output = %s", out.String())
	}
	status = http.StatusInternalServerError
	if err := cmdPurge(ctx, []string{"s"}); ExitCode(err) != ExitAPI {
		t.Fatalf("failed purge exit = %d", ExitCode(err))
	}
	status = http.StatusUnauthorized
	if err := cmdPurge(ctx, []string{"s"}); ExitCode(err) != ExitAuth || strings.Contains(err.Error(), "test-token") {
		t.Fatalf("auth exit = %d (%v)", ExitCode(err), err)
	}
}
