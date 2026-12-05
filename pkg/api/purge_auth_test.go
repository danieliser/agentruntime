package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danieliser/agentruntime/pkg/agent"
	durablesqlite "github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/runtime"
	"github.com/danieliser/agentruntime/pkg/session"
)

func TestPurgeRoutesRequireBearerToken(t *testing.T) {
	dataDir := t.TempDir()
	store, err := durablesqlite.Open(filepath.Join(dataDir, "agentd.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	manager := session.NewManager()
	t.Cleanup(manager.ShutdownAll)
	server := NewServer(manager, runtime.NewLocalRuntime(), agent.NewRegistry(), ServerConfig{
		DataDir: dataDir, LogDir: filepath.Join(dataDir, "logs"), AuthToken: "synthetic-purge-token",
		DurableStore: store, EventBroker: eventstream.New(store),
	})
	httpServer := httptest.NewServer(server.router)
	t.Cleanup(httpServer.Close)

	send := func(method, path, token, body string) int {
		request, err := http.NewRequest(method, httpServer.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	for _, token := range []string{"", "wrong-token"} {
		if status := send(http.MethodDelete, "/api/v1/sessions/any", token, ""); status != http.StatusUnauthorized {
			t.Fatalf("DELETE with token %q = %d", token, status)
		}
		if status := send(http.MethodPost, "/api/v1/sessions/purge", token, `{"before":"2030-01-01T00:00:00Z"}`); status != http.StatusUnauthorized {
			t.Fatalf("bulk purge with token %q = %d", token, status)
		}
	}
	if status := send(http.MethodDelete, "/api/v1/sessions/any", "synthetic-purge-token", ""); status != http.StatusNotFound {
		t.Fatalf("authorized DELETE of unknown session = %d", status)
	}
}
