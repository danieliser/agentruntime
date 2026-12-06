package mediaredact

import (
	"bytes"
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
