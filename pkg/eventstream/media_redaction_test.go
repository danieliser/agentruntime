package eventstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/memory"
	"github.com/danieliser/agentruntime/pkg/mediaredact"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

func syntheticImageBase64() string {
	image := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	for len(image) < 2048 {
		image = append(image, byte(len(image)%241))
	}
	return base64.StdEncoding.EncodeToString(image)
}

func TestIngestStoresMediaMarkersAndPublishesProviderBytes(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	createStreamSession(t, ctx, store, "session-media")
	broker := New(store)
	observed := make(chan durable.Event, 1)
	broker.SetCommittedObserver(func(event durable.Event) { observed <- event })
	subscription, err := broker.Subscribe(ctx, "session-media", 0, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = subscription.Close() })

	encoded := syntheticImageBase64()
	raw := []byte(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}]}}`)
	params := IngestParams{SessionID: "session-media", Generation: 1, Record: nativeprotocol.Record{
		Provider: nativeprotocol.ProviderClaude, Stream: nativeprotocol.StreamProviderStdout,
		Ordinal: 1, Timestamp: time.Unix(300, 0).UTC(), Raw: raw,
	}}
	returned, err := broker.Ingest(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(returned.Raw, raw) {
		t.Fatal("ingest did not return the provider's own record")
	}

	live, err := subscription.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(live.Raw, raw) || !strings.Contains(string(live.Payload), encoded) {
		t.Fatal("live subscriber did not receive the record as produced")
	}
	if got := <-observed; bytes.Contains(got.Raw, []byte(encoded[:40])) {
		t.Fatal("observer was handed the media payload")
	}

	page, err := store.ListEvents(ctx, durable.EventQuery{SessionID: "session-media"})
	if err != nil {
		t.Fatal(err)
	}
	stored := page.Events[0]
	for name, value := range map[string][]byte{"raw": stored.Raw, "payload": stored.Payload} {
		if bytes.Contains(value, []byte(encoded[:40])) {
			t.Fatalf("stored %s holds the media payload", name)
		}
	}
	if !bytes.Contains(stored.Raw, []byte(`"source":{"type":"`+mediaredact.MarkerSourceType+`"`)) || !json.Valid(stored.Payload) {
		t.Fatalf("stored raw = %s", stored.Raw)
	}

	// An exact retry of the same provider record is still idempotent.
	again, err := broker.Ingest(ctx, params)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if again.Sequence != stored.Sequence {
		t.Fatalf("retry sequence = %d, want %d", again.Sequence, stored.Sequence)
	}
}

func TestControlAndTerminalPayloadsAreRedacted(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	createStreamSession(t, ctx, store, "session-control-media")
	broker := New(store)
	encoded := syntheticImageBase64()
	command, _ := json.Marshal(map[string]string{"text": "look at data:image/png;base64," + encoded})
	params := ControlParams{SessionID: "session-control-media", Generation: 1, IdempotencyKey: "k1", Timestamp: time.Unix(301, 0).UTC(), Kind: "prompt", Payload: command}
	if _, err := broker.BeginControl(ctx, params); err != nil {
		t.Fatal(err)
	}
	if _, err := broker.CompleteControl(ctx, params); err != nil {
		t.Fatal(err)
	}
	probe, err := broker.ProbeControl(ctx, params)
	if err != nil || !probe.AlreadyDispatched {
		t.Fatalf("probe = %+v, %v", probe, err)
	}
	page, err := store.ListEvents(ctx, durable.EventQuery{SessionID: "session-control-media"})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range page.Events {
		if bytes.Contains(event.Raw, []byte(encoded[:40])) || bytes.Contains(event.Payload, []byte(encoded[:40])) {
			t.Fatalf("control event %s holds the media payload", event.Type)
		}
	}
}

func TestPersistMediaKeepsRecordsExact(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	createStreamSession(t, ctx, store, "session-keep-media")
	broker := New(store)
	broker.SetPersistMedia(true)
	raw := []byte(`{"type":"user","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + syntheticImageBase64() + `"}}]}}`)
	if _, err := broker.Ingest(ctx, IngestParams{SessionID: "session-keep-media", Generation: 1, Record: nativeprotocol.Record{
		Provider: nativeprotocol.ProviderClaude, Stream: nativeprotocol.StreamProviderStdout, Ordinal: 1, Timestamp: time.Unix(302, 0).UTC(), Raw: raw,
	}}); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListEvents(ctx, durable.EventQuery{SessionID: "session-keep-media"})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(page.Events[0].Raw, raw) {
		t.Fatal("persist-media did not keep the record exact")
	}
}
