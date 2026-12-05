package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/cliupdate"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/session"
)

type stubCLIUpdates struct{ status cliupdate.Status }

func (s stubCLIUpdates) Status() cliupdate.Status { return s.status }

func fetchCapabilities(t *testing.T, cfg ServerConfig) map[string]json.RawMessage {
	t.Helper()
	const token = "test-capability-token-that-is-long-enough-123456"
	cfg.LogDir, cfg.AuthToken, cfg.ListenerScope = filepath.Join(t.TempDir(), "logs"), token, "loopback"
	server := NewServer(session.NewManager(), runtime.NewLocalRuntime(), agent.DefaultRegistry(), cfg)
	httpServer := httptest.NewServer(server.router)
	defer httpServer.Close()
	request, err := http.NewRequest(http.MethodGet, httpServer.URL+"/api/v1/capabilities", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Data
}

func TestV1CapabilitiesReportCLIUpdates(t *testing.T) {
	checked := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	data := fetchCapabilities(t, ServerConfig{CLIUpdates: stubCLIUpdates{cliupdate.Status{
		AutoUpdate: true, Pinned: []string{"codex"}, Interval: "6h0m0s", LastCheckAt: &checked, LastResult: cliupdate.ResultUpdated,
		Images: map[string]string{"claude": "agentruntime-agent-claude:2.6.3-cc2.1.340"},
		CLIs:   []cliupdate.CLIStatus{{Name: "claude-code", Supported: true, InUse: map[string]string{"claude": "2.1.340"}, Release: map[string]string{"claude": "2.1.337"}, Latest: "2.1.340"}},
	}}})
	var status cliupdate.Status
	if err := json.Unmarshal(data["cli_updates"], &status); err != nil {
		t.Fatalf("cli_updates = %s: %v", data["cli_updates"], err)
	}
	if !status.AutoUpdate || status.LastResult != "updated" || status.LastCheckAt == nil || !status.LastCheckAt.Equal(checked) ||
		status.Pinned[0] != "codex" || status.CLIs[0].InUse["claude"] != "2.1.340" {
		t.Fatalf("status = %+v", status)
	}
}

func TestV1CapabilitiesOmitCLIUpdatesWithoutAnUpdater(t *testing.T) {
	if raw, ok := fetchCapabilities(t, ServerConfig{})["cli_updates"]; ok {
		t.Fatalf("cli_updates without an updater: %s", raw)
	}
}
