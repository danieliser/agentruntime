package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	durablesqlite "github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

func TestConfiguredRedactMediaEnvironmentOverride(t *testing.T) {
	t.Setenv("AGENTD_REDACT_MEDIA", "")
	if got, err := configuredRedactMedia(true); err != nil || !got {
		t.Fatalf("default = %v, %v", got, err)
	}
	t.Setenv("AGENTD_REDACT_MEDIA", "false")
	if got, err := configuredRedactMedia(true); err != nil || got {
		t.Fatalf("env false = %v, %v", got, err)
	}
	t.Setenv("AGENTD_REDACT_MEDIA", "maybe")
	if _, err := configuredRedactMedia(true); err == nil {
		t.Fatal("invalid env accepted")
	}
}

func TestRedactExistingMediaRewritesPre264DataAndRefusesWhileRunning(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	frame := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	for len(frame) < 64<<10 {
		frame = append(frame, byte((len(frame)*13)%251))
	}
	encoded := base64.StdEncoding.EncodeToString(frame)
	record := []byte(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}]}}`)

	// Data as a 2.6.3 daemon stored it: media kept everywhere.
	store, err := durablesqlite.Open(filepath.Join(dataDir, "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSession(ctx, durable.CreateSessionParams{
		SessionID: "legacy-media", IdempotencyKey: "legacy-media", RequestHash: "sha256:x",
		RequestManifest: json.RawMessage(`{"agent":"claude"}`), Agent: "claude", Runtime: "docker", CreatedAt: time.Unix(100, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateGeneration(ctx, durable.CreateGenerationParams{
		SessionID: "legacy-media", Runtime: "docker", ContainerID: "c1", ImageReference: "img", ImageDigest: "sha256:i",
		SandboxProfile: "p", DockerLogDriver: "local", DockerLogOptions: json.RawMessage(`{}`), CreatedAt: time.Unix(101, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	broker := eventstream.New(store)
	broker.SetPersistMedia(true)
	for ordinal := int64(1); ordinal <= 5; ordinal++ {
		if _, err := broker.Ingest(ctx, eventstream.IngestParams{SessionID: "legacy-media", Generation: 1, Record: nativeprotocol.Record{
			Provider: nativeprotocol.ProviderClaude, Stream: nativeprotocol.StreamProviderStdout, Ordinal: ordinal,
			Timestamp: time.Unix(101+ordinal, 0).UTC(), Raw: record,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	write := func(relative string, data []byte) {
		path := filepath.Join(dataDir, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("logs/legacy-media.ndjson", append(append([]byte(nil), record...), '\n'))
	write("claude-sessions/legacy-media/projects/-workspace/s.jsonl", append(append([]byte(nil), record...), '\n'))
	write("claude-sessions/legacy-media/image-cache/f.png", frame)
	write("backups/pre-264/agentd.sqlite", []byte("snapshot"))

	// Refused while the database is open (a running daemon).
	if err := runRedactExistingMedia(dataDir, io.Discard); err == nil {
		t.Fatal("maintenance ran while the store was open")
	}
	unlock, err := lockDataDir(dataDir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runRedactExistingMedia(dataDir, io.Discard); err == nil || !strings.Contains(err.Error(), "stop agentd") {
		t.Fatalf("maintenance ran while a daemon held the data dir lock: %v", err)
	}
	unlock()

	var out bytes.Buffer
	if err := runRedactExistingMedia(dataDir, &out); err != nil {
		t.Fatalf("maintenance: %v\n%s", err, out.String())
	}
	var report struct {
		Database durable.StoredMediaReport `json:"database"`
		Logs     struct {
			FilesRewritten int `json:"files_rewritten"`
		}
		ProviderHomes struct {
			FilesRewritten int `json:"files_rewritten"`
			FilesRemoved   int `json:"files_removed"`
		} `json:"provider_homes"`
		Reclaim    *durable.ReclaimReport `json:"reclaim"`
		NotChanged []string               `json:"not_changed"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("report: %v\n%s", err, out.String())
	}
	if report.Database.Events != 5 || report.Logs.FilesRewritten != 1 || report.ProviderHomes.FilesRewritten != 1 || report.ProviderHomes.FilesRemoved != 1 {
		t.Fatalf("report = %s", out.String())
	}
	if report.Reclaim == nil || report.Reclaim.Mode != "vacuum" || report.Reclaim.BytesAfter >= report.Reclaim.BytesBefore {
		t.Fatalf("reclaim = %+v", report.Reclaim)
	}
	if len(report.NotChanged) == 0 || report.NotChanged[0] != "backups/pre-264" {
		t.Fatalf("not_changed = %v", report.NotChanged)
	}
	needle := []byte(encoded[20000:20064])
	err = filepath.WalkDir(dataDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, needle) || bytes.Contains(data, frame[30000:30064]) {
			t.Errorf("media survives in %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := durablesqlite.Open(filepath.Join(dataDir, "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.CheckIntegrity(ctx); err != nil {
		t.Fatalf("integrity after maintenance: %v", err)
	}
}
