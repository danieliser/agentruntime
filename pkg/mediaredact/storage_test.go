package mediaredact

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestExternalizeDocumentAndAudio(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"input_audio":{"data":"UklGRg==","format":"wav"},"file_data":"JVBERi0="}`)
	changed, err := Externalize(raw, dir, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ body, mediaType string }{
		{"RIFF", "audio/wav"}, {"%PDF-", "application/pdf"},
	} {
		ref := describe([]byte(test.body), test.mediaType)
		if !bytes.Contains(changed, []byte(ref.reference())) {
			t.Fatalf("missing media reference in %s", changed)
		}
		path := filepath.Join(SessionDir(dir, "fixture"), "media", ref.sha256)
		body, err := os.ReadFile(path)
		if err != nil || string(body) != test.body {
			t.Fatalf("read blob: %q: %v", body, err)
		}
	}
}

func TestDiscardStoresTheBlobButLeavesNoReference(t *testing.T) {
	frame := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), make([]byte, 600)...)
	encoded := base64.StdEncoding.EncodeToString(frame)
	digest := fmt.Sprintf("%x", sha256.Sum256(frame))
	record := []byte(`{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}],"base64":"` + encoded + `"}`)
	dir := t.TempDir()
	stored, err := Discard(record, dir, "session")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{DiscardedSourceType, DiscardedPrefix, digest} {
		if !bytes.Contains(stored, []byte(want)) {
			t.Fatalf("missing %q in %s", want, stored)
		}
	}
	if bytes.Contains(stored, []byte("media/")) || bytes.Contains(stored, []byte(encoded)) {
		t.Fatalf("payload or reference kept: %s", stored)
	}
	if _, err := os.Stat(filepath.Join(SessionDir(dir, "session"), "media", digest)); err != nil {
		t.Fatalf("blob not usable during the session: %v", err)
	}
	if again, changed := Discarded(record); !changed || !bytes.Equal(again, stored) {
		t.Fatalf("Discarded differs: %s", again)
	}
}
