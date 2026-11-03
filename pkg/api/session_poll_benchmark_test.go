package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	durablesqlite "github.com/danieliser/agentruntime/pkg/durable/sqlite"
	"github.com/gin-gonic/gin"
)

// Eleven writers append provider records while readers poll the actual GET handler.
// Setup/history are excluded; all IO is confined to a disposable SQLite database.
func BenchmarkGetSessionConcurrentStreaming(b *testing.B) {
	gin.SetMode(gin.TestMode)
	store, err := durablesqlite.Open(filepath.Join(b.TempDir(), "sessions.sqlite"))
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const sessions = 11
	ids := make([]string, sessions)
	var ordinal atomic.Int64
	appendEvent := func(ctx context.Context, id string) error {
		_, err := store.AppendEvent(ctx, durable.AppendEventParams{
			SessionID: id, Generation: 1, EventID: fmt.Sprint(ordinal.Add(1)), SchemaVersion: "1.0",
			Type: "content.delta", Stream: durable.StreamProviderStdout, Timestamp: time.Now().UTC(),
			Payload: json.RawMessage(`{"text":"delta"}`), Raw: []byte(strings.Repeat("x", 8192)),
		})
		return err
	}
	for i := range ids {
		id := fmt.Sprintf("stream-%d", i)
		ids[i] = id
		_, err := store.CreateSession(ctx, durable.CreateSessionParams{SessionID: id, IdempotencyKey: id, RequestHash: id, RequestManifest: json.RawMessage(`{}`), Agent: "fixture", Runtime: "test", CreatedAt: time.Now()})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := store.CreateGeneration(ctx, durable.CreateGenerationParams{SessionID: id, Runtime: "test", ContainerID: id, ImageReference: "fixture", ImageDigest: "sha256:fixture", SandboxProfile: "fixture", CreatedAt: time.Now()}); err != nil {
			b.Fatal(err)
		}
		for range 1000 {
			if err := appendEvent(ctx, id); err != nil {
				b.Fatal(err)
			}
		}
	}
	server := &Server{durableStore: store, native: make(map[string]*activeNativeSession)}
	for _, id := range ids {
		for _, transition := range [][2]durable.SessionState{{durable.StateCreated, durable.StateStarting}, {durable.StateStarting, durable.StateRunning}} {
			if _, err := store.TransitionSession(ctx, durable.TransitionSessionParams{SessionID: id, From: transition[0], To: transition[1], At: time.Now()}); err != nil {
				b.Fatal(err)
			}
		}
		server.native[id] = newActiveNativeSession(nil)
	}
	poll := func(id string) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Params = gin.Params{{Key: "id", Value: id}}
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/sessions/"+id, nil)
		server.handleV1GetSession(c)
		if recorder.Code != http.StatusOK {
			b.Errorf("GET status %d", recorder.Code)
		}
	}
	for _, id := range ids {
		poll(id)
	}
	var writers sync.WaitGroup
	for _, id := range ids {
		writers.Add(1)
		go func(id string) {
			defer writers.Done()
			for ctx.Err() == nil {
				if err := appendEvent(ctx, id); err != nil {
					if ctx.Err() == nil {
						b.Error(err)
					}
					return
				}
			}
		}(id)
	}
	b.ResetTimer()
	var reads atomic.Int64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			poll(ids[int(reads.Add(1))%sessions])
		}
	})
	b.StopTimer()
	cancel()
	writers.Wait()
}
