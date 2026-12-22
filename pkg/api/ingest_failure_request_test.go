package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danieliser/agentruntime/pkg/agent"
	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/danieliser/agentruntime/pkg/eventstream"
	"github.com/danieliser/agentruntime/pkg/session"
)

// failingRequestStore refuses to store the provider record that opens a
// request, as a full disk or a SQLite error would.
type failingRequestStore struct{ durable.Store }

func (s failingRequestStore) AppendEvent(ctx context.Context, params durable.AppendEventParams) (durable.AppendEventResult, error) {
	if params.Type == "control.approval.request" {
		return durable.AppendEventResult{}, errors.New("disk full")
	}
	return s.Store.AppendEvent(ctx, params)
}

// A request whose provider record could not be stored is still listed and
// still expires on its clock, so the provider gets a decline instead of
// waiting for the session timeout, and it ends in exactly one outcome.
func TestRequestWhoseRecordWasNotStoredStillExpires(t *testing.T) {
	inner, err := sqlite.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	store := failingRequestStore{inner}
	registry := agent.NewRegistry()
	registry.Register(&approvalAgent{script: answerThenFinish})
	config := ServerConfig{DataDir: t.TempDir(), LogDir: filepath.Join(t.TempDir(), "logs"), DurableStore: store, EventBroker: eventstream.New(store)}
	server := NewServer(session.NewManager(), &continuationRuntime{name: "local"}, registry, config)
	httpServer := httptest.NewServer(server.router)
	t.Cleanup(httpServer.Close)

	id, status, body := createApprovalSession(t, httpServer.URL, map[string]any{"approval_timeout": "2s", "timeout": "1m"})
	if status != http.StatusCreated {
		t.Fatalf("create %d %s", status, body)
	}
	eventually(t, "the request listed", func() bool {
		_, listed := getJSON(t, httpServer.URL+"/api/v1/sessions/"+id+"/approvals")
		return strings.Contains(listed, `"request_id":"r1"`)
	})
	waitForType(t, store, id, "approval.expired")
	// The decline reached the provider, which then exits. Wait for the
	// session's end, whose cancellation must not add a second outcome.
	eventually(t, "the provider exit", func() bool {
		sess := server.sessions.Get(id)
		if sess == nil {
			return false
		}
		snapshot := sess.Snapshot()
		return snapshot.EndedAt != nil
	})
	outcomes := 0
	for _, eventType := range storedEventTypes(t, store, id) {
		switch eventType {
		case "control.approval.request":
			t.Fatal("the refused provider record was stored")
		case "approval.resolved", "approval.expired", "approval.cancelled":
			outcomes++
		}
	}
	if outcomes != 1 {
		t.Fatalf("outcomes %d in %v", outcomes, storedEventTypes(t, store, id))
	}
	expired := eventPayloads(t, store, id, "approval.expired")
	var event approvalEvent
	_ = json.Unmarshal(expired[0], &event)
	if event.ProviderNotified == nil || !*event.ProviderNotified {
		t.Fatalf("expired %s", expired[0])
	}
}
