package api

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/durable"
	durablesqlite "github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
	"github.com/danieliser/agentruntime/pkg/runtime"
)

// midTurnAgent reports an image, then holds the turn open until finish exists,
// so a test can look at the session while it is still running.
type midTurnAgent struct {
	finish  string
	encoded string
	exit    int
}

func (*midTurnAgent) Name() string { return "claude" }

func (fixture *midTurnAgent) BuildCmd(string, agent.AgentConfig) ([]string, error) {
	user := `{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_frame","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + fixture.encoded + `"}}]}]}}`
	result := `{"type":"result","subtype":"success","is_error":false,"result":"done"}`
	if fixture.exit != 0 {
		result = `{"type":"result","subtype":"error_during_execution","is_error":true}`
	}
	return []string{"/bin/sh", "-c", `IFS= read -r prompt
printf '%s\n' '{"type":"system","subtype":"init","session_id":"claude-media-session"}' "$2"
printf '%s\n' "$4" >&2
while [ ! -f "$1" ]; do sleep 0.02; done
printf '%s\n' "$3"`, "--", fixture.finish, user, result, "frame preview data:image/png;base64," + fixture.encoded}, nil
}

func (*midTurnAgent) ParseOutput([]byte) (*agent.AgentResult, bool) { return nil, false }

type discardFixture struct {
	*mediaTestServer
	finish, encoded, sha string
	frame                []byte
}

func newDiscardFixture(t *testing.T, exit int) *discardFixture {
	t.Helper()
	frame := syntheticFrame(4096)
	fixture := &discardFixture{
		finish: filepath.Join(t.TempDir(), "finish"), frame: frame,
		encoded: base64.StdEncoding.EncodeToString(frame), sha: fmt.Sprintf("%x", sha256.Sum256(frame)),
	}
	fixture.mediaTestServer = newMediaTestServer(t, &midTurnAgent{finish: fixture.finish, encoded: fixture.encoded, exit: exit})
	fixture.server.persistMedia = true
	fixture.server.eventBroker.SetPersistMedia(true)
	fixture.server.eventBroker.SetMediaDirectory(fixture.dataDir)
	return fixture
}

func (f *discardFixture) start(t *testing.T, key string, discard bool, timeout ...string) string {
	t.Helper()
	request := map[string]any{
		"idempotency_key": key, "agent": "claude", "runtime": "test", "prompt": "check frame", "discard_media": discard,
	}
	if len(timeout) > 0 {
		request["timeout"] = timeout[0]
	}
	response := postV1Session(t, f.URL, request)
	defer response.Body.Close()
	var created struct {
		Data v1SessionData `json:"data"`
	}
	decodeJSON(t, response.Body, &created)
	if created.Data.SessionID == "" || created.Data.DiscardMedia != discard {
		t.Fatalf("create: status=%d data=%+v", response.StatusCode, created.Data)
	}
	return created.Data.SessionID
}

func (f *discardFixture) blob(id string) string {
	return filepath.Join(f.server.sessionFilesDir(id), "media", f.sha)
}

// assertNothingKept checks every file under the data directory, database
// included, for the payload.
func (f *discardFixture) assertNothingKept(t *testing.T, id string) {
	t.Helper()
	waitForDurableTerminal(t, f.store, id)
	waitForFileGone(t, filepath.Dir(f.blob(id)))
	page, err := f.store.ListEvents(context.Background(), durable.EventQuery{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	for _, event := range page.Events {
		stored = append(append(stored, event.Raw...), event.Payload...)
	}
	for _, want := range []string{mediaredact.DiscardedSourceType, mediaredact.DiscardedPrefix, f.sha} {
		if !bytes.Contains(stored, []byte(want)) {
			t.Fatalf("stored events lack %q", want)
		}
	}
	if bytes.Contains(stored, []byte("media/"+f.sha)) {
		t.Fatal("stored events still point at a fetchable media file")
	}
	logged, err := os.ReadFile(filepath.Join(f.dataDir, "logs", id+".ndjson"))
	if err != nil || !bytes.Contains(logged, []byte(mediaredact.DiscardedSourceType)) {
		t.Fatalf("diagnostic log lacks the discarded marker: %v", err)
	}
	response, err := http.Get(f.URL + "/api/v1/sessions/" + id + "/media/" + f.sha)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound || !bytes.Contains(body, []byte("discarded")) {
		t.Fatalf("media route: status=%d body=%s", response.StatusCode, body)
	}
	for _, needle := range [][]byte{[]byte(f.encoded[1000:1064]), f.frame[2000:2064]} {
		if hits := filesContaining(t, f.dataDir, needle); len(hits) > 0 {
			t.Fatalf("media payload kept in %v", hits)
		}
	}
}

func TestDiscardMediaIsUsableDuringTheSessionAndGoneAfterIt(t *testing.T) {
	f := newDiscardFixture(t, 0)
	id := f.start(t, "discard", true)
	waitForFile(t, f.blob(id))

	// What Claude Code and the agent leave behind in AgentD-owned directories.
	line := `{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + f.encoded + `"}}]}}` + "\n"
	transcript := filepath.Join(f.dataDir, "claude-sessions", id, "projects", "-workspace", "session.jsonl")
	cached := filepath.Join(f.dataDir, "claude-sessions", id, "image-cache", "frame.png")
	output := filepath.Join(f.server.sessionFilesDir(id), "outputs", "copy.png")
	report := filepath.Join(f.server.sessionFilesDir(id), "outputs", "report.txt")
	for path, data := range map[string][]byte{transcript: []byte(line), cached: f.frame, output: f.frame, report: []byte("clean")} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.assertNothingKept(t, id)
	var capabilities struct {
		Data v1Capabilities `json:"data"`
	}
	answer, err := http.Get(f.URL + "/api/v1/capabilities")
	if err != nil {
		t.Fatal(err)
	}
	decodeJSON(t, answer.Body, &capabilities)
	answer.Body.Close()
	if media := capabilities.Data.SessionMedia; !media.DiscardMedia || media.Storage != "preserve" {
		t.Fatalf("capabilities: %+v", media)
	}
	var purge struct {
		Data purgeResponse `json:"data"`
	}
	status := purgeRequestStatus(t, http.MethodPost, f.URL+"/api/v1/sessions/purge", map[string]any{"ids": []string{id}, "dry_run": true}, &purge)
	if status != http.StatusOK || len(purge.Data.Sessions) != 1 || !purge.Data.Sessions[0].DiscardMedia {
		t.Fatalf("purge report: status=%d %+v", status, purge.Data)
	}
	if data, err := os.ReadFile(report); err != nil || string(data) != "clean" {
		t.Fatalf("text output changed: %q %v", data, err)
	}
	if data, err := os.ReadFile(transcript); err != nil || !bytes.Contains(data, []byte("redacted by AgentD")) {
		t.Fatalf("transcript is not a resumable placeholder: %v", err)
	}
}

func TestDiscardMediaOnFailureAndCancel(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		f := newDiscardFixture(t, 1)
		id := f.start(t, "discard-failed", true)
		waitForFile(t, f.blob(id))
		if err := os.WriteFile(f.finish, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.assertNothingKept(t, id)
	})
	t.Run("timed out", func(t *testing.T) {
		f := newDiscardFixture(t, 0)
		id := f.start(t, "discard-timeout", true, "1s")
		waitForFile(t, f.blob(id))
		f.assertNothingKept(t, id)
	})
	t.Run("cancelled", func(t *testing.T) {
		f := newDiscardFixture(t, 0)
		id := f.start(t, "discard-cancelled", true)
		waitForFile(t, f.blob(id))
		request, err := http.NewRequest(http.MethodPost, f.URL+"/api/v1/sessions/"+id+"/cancel", strings.NewReader(`{"idempotency_key":"cancel-it"}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil || response.StatusCode >= 300 {
			t.Fatalf("cancel: %v %v", response, err)
		}
		response.Body.Close()
		f.assertNothingKept(t, id)
	})
}

func TestMediaIsKeptWithoutTheFlag(t *testing.T) {
	f := newDiscardFixture(t, 0)
	id := f.start(t, "kept", false)
	if err := os.WriteFile(f.finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForDurableTerminal(t, f.store, id)
	if data, err := os.ReadFile(f.blob(id)); err != nil || !bytes.Equal(data, f.frame) {
		t.Fatalf("media not preserved: %v", err)
	}
}

// A daemon that stopped between a session's end and its cleanup finishes the
// cleanup at the next start.
func TestDiscardMediaSweepFinishesAnInterruptedCleanup(t *testing.T) {
	f := newDiscardFixture(t, 0)
	id := f.start(t, "sweep", true)
	if err := os.WriteFile(f.finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.assertNothingKept(t, id)
	if err := os.MkdirAll(filepath.Dir(f.blob(id)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.blob(id), f.frame, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.server.discardMarker(id)); err != nil {
		t.Fatal(err)
	}
	f.server.sweepDiscardedMedia(context.Background())
	if _, err := os.Stat(f.blob(id)); !os.IsNotExist(err) {
		t.Fatalf("media survived the sweep: %v", err)
	}
}

func TestDiscardMediaAdmission(t *testing.T) {
	f := newDiscardFixture(t, 0)
	if err := os.WriteFile(f.finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	source := f.start(t, "source", true)
	waitForDurableTerminal(t, f.store, source)
	for name, request := range map[string]SessionRequest{
		"local runtime":  {Agent: "claude", Runtime: "local", DiscardMedia: true},
		"other agent":    {Agent: "grok", Runtime: "docker", DiscardMedia: true},
		"resumes":        {Agent: "claude", Runtime: "docker", DiscardMedia: true, ResumeSession: source},
		"imports":        {Agent: "claude", Runtime: "docker", DiscardMedia: true, ResumeStateID: "state"},
		"resumed source": {Agent: "claude", Runtime: "docker", ResumeSession: source},
	} {
		if err := f.server.validateDiscardMedia(context.Background(), request, request.Runtime); !durable.IsCode(err, durable.CodeInvalidArgument) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := f.server.validateDiscardMedia(context.Background(), SessionRequest{Agent: "codex", DiscardMedia: true}, "docker"); err != nil {
		t.Fatal(err)
	}
}

// volumeRuntime keeps one provider-state volume as a tar stream in memory.
type volumeRuntime struct {
	runtime.Runtime
	volumes map[string][]byte
}

func (*volumeRuntime) Name() string { return "docker" }
func (v *volumeRuntime) ExportProviderState(_ context.Context, _, name string, w io.Writer) error {
	data, ok := v.volumes[name]
	if !ok {
		return fmt.Errorf("no volume")
	}
	_, err := w.Write(data)
	return err
}
func (v *volumeRuntime) ImportProviderState(_ context.Context, _, name string, r io.Reader) error {
	data, err := io.ReadAll(r)
	v.volumes[name] = data
	return err
}
func (v *volumeRuntime) RemoveProviderState(_ context.Context, name string) error {
	delete(v.volumes, name)
	return nil
}

func TestDiscardMediaScrubsTheProviderStateVolume(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(syntheticFrame(4096))
	line := `{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}}` + "\n"
	dataDir := t.TempDir()
	store, err := durablesqlite.Open(filepath.Join(dataDir, "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	volumes := &volumeRuntime{volumes: map[string][]byte{"agentruntime-vol-scrub": tarOf(t, "./p/session.jsonl", line)}}
	server := &Server{dataDir: dataDir, durableStore: store, runtimes: map[string]runtime.Runtime{"docker": volumes}, runtime: volumes}
	manifest, _ := json.Marshal(map[string]any{"discard_media": true, "persist_session": true})
	created, err := store.CreateSession(context.Background(), durable.CreateSessionParams{
		SessionID: "scrub", IdempotencyKey: "scrub", RequestHash: "fixture", RequestManifest: manifest, Agent: "claude", Runtime: "docker",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.scrubProviderVolume(context.Background(), created.Session); err != nil {
		t.Fatal(err)
	}
	kept := volumes.volumes["agentruntime-vol-scrub"]
	if bytes.Contains(kept, []byte(encoded[1000:1064])) || !bytes.Contains(kept, []byte("redacted by AgentD")) {
		t.Fatalf("volume not scrubbed: %d bytes", len(kept))
	}
	// A volume that cannot be filtered is removed rather than kept.
	volumes.volumes["agentruntime-vol-scrub"] = []byte(strings.Repeat("not a tar", 200))
	if err := server.scrubProviderVolume(context.Background(), created.Session); err == nil {
		t.Fatal("expected the filter failure to be reported")
	}
	if _, left := volumes.volumes["agentruntime-vol-scrub"]; left {
		t.Fatal("unfilterable volume was kept")
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dataDir, ".discard-media-*")); len(leftovers) > 0 {
		t.Fatalf("scrub spool left behind: %v", leftovers)
	}
}

func tarOf(t *testing.T, name, content string) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := tar.NewWriter(&out)
	if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", path)
}
