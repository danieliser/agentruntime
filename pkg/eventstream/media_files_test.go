package eventstream

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/durable/memory"
	"github.com/danieliser/agentruntime/pkg/nativeprotocol"
)

func TestPersistMediaStoresReferences(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	defer store.Close()
	createStreamSession(t, ctx, store, "media-session")
	broker := New(store)
	broker.SetPersistMedia(true)
	broker.SetMediaDirectory(t.TempDir())
	base64 := syntheticImageBase64()
	raw := []byte(`{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + base64 + `"}}]}}`)
	_, err := broker.Ingest(ctx, IngestParams{SessionID: "media-session", Generation: 1, Record: nativeprotocol.Record{
		Provider: nativeprotocol.ProviderClaude, Stream: nativeprotocol.StreamProviderStdout, Raw: raw, Ordinal: 1, Timestamp: time.Now(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.ListEvents(ctx, durable.EventQuery{SessionID: "media-session"})
	if err != nil {
		t.Fatal(err)
	}
	event := page.Events[0]
	if bytes.Contains(event.Raw, []byte(base64)) || !bytes.Contains(event.Raw, []byte("agentd_media")) {
		t.Fatal("durable event did not replace inline media with a reference")
	}
}

func TestLegacyInlineMediaRemainsReadableAfterUpgrade(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	defer store.Close()
	createStreamSession(t, ctx, store, "legacy-media")
	raw := []byte(`{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + syntheticImageBase64() + `"}}]}}`)
	input := IngestParams{SessionID: "legacy-media", Generation: 1, Record: nativeprotocol.Record{
		Provider: nativeprotocol.ProviderClaude, Stream: nativeprotocol.StreamProviderStdout, Raw: raw, Ordinal: 1, Timestamp: time.Now(),
	}}
	old := New(store)
	old.SetPersistMedia(true)
	initial, err := old.Ingest(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	upgraded := New(store)
	upgraded.SetPersistMedia(true)
	upgraded.SetMediaDirectory(t.TempDir())
	retry, err := upgraded.Ingest(ctx, input)
	if err != nil || retry.Sequence != initial.Sequence || !bytes.Equal(retry.Raw, raw) {
		t.Fatalf("legacy retry sequence=%d err=%v", retry.Sequence, err)
	}
	stream, err := upgraded.Subscribe(ctx, input.SessionID, 0, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	replay, err := stream.Next(ctx)
	if err != nil || !bytes.Equal(replay.Raw, raw) {
		t.Fatalf("legacy replay changed, err=%v", err)
	}
}
