package mediaredact

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRewriteFileAndRedactTree(t *testing.T) {
	root := t.TempDir()
	encoded := base64.StdEncoding.EncodeToString(syntheticPNG(1200))
	transcript := filepath.Join(root, "projects", "-workspace", "s.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	content := "{\"type\":\"user\",\"message\":{\"content\":[{\"type\":\"image\",\"source\":{\"type\":\"base64\",\"media_type\":\"image/png\",\"data\":\"" + encoded + "\"}}]}}\n{\"type\":\"assistant\"}\n"
	if err := os.WriteFile(transcript, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(transcript, old, old); err != nil {
		t.Fatal(err)
	}
	cached := filepath.Join(root, "image-cache", "frame.png")
	if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cached, syntheticPNG(800), 0o600); err != nil {
		t.Fatal(err)
	}
	untouched := filepath.Join(root, "settings.json")
	if err := os.WriteFile(untouched, []byte(`{"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cached, filepath.Join(root, "link.png")); err != nil {
		t.Fatal(err)
	}

	report, err := RedactTree(root, ModeTranscript, true)
	if err != nil {
		t.Fatal(err)
	}
	if report.FilesRewritten != 1 || report.FilesRemoved != 1 || report.Payloads != 1 {
		t.Fatalf("report = %+v", report)
	}
	got, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(got, []byte(encoded[:40])) || !bytes.HasSuffix(got, []byte("\n{\"type\":\"assistant\"}\n")) {
		t.Fatalf("transcript = %s", got)
	}
	info, err := os.Stat(transcript)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || !info.ModTime().Equal(old) {
		t.Fatalf("mode/mtime not kept: %v %v", info.Mode(), info.ModTime())
	}
	if _, err := os.Stat(cached); !os.IsNotExist(err) {
		t.Fatalf("media file kept: %v", err)
	}
	if data, _ := os.ReadFile(untouched); string(data) != `{"theme":"dark"}` {
		t.Fatalf("unrelated file changed: %s", data)
	}
	if _, err := os.Lstat(filepath.Join(root, "link.png")); err != nil {
		t.Fatalf("symlink was touched: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Dir(transcript))
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

func TestFilterTarRedactsTranscriptsAndDropsMedia(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(syntheticJPEG(900))
	var input bytes.Buffer
	writer := tar.NewWriter(&input)
	add := func(name string, body []byte) {
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.WriteHeader(&tar.Header{Name: "proj/", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		t.Fatal(err)
	}
	add("proj/s.jsonl", []byte(`{"message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"`+encoded+`"}}]}}`+"\n"))
	add("proj/frame.jpg", syntheticJPEG(900))
	add("proj/notes.txt", []byte("plain"))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	report, err := FilterTar(&output, &input, ModeTranscript)
	if err != nil {
		t.Fatal(err)
	}
	if report.FilesRewritten != 1 || report.FilesRemoved != 1 {
		t.Fatalf("report = %+v", report)
	}
	reader := tar.NewReader(&output)
	names := map[string][]byte{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(reader)
		names[header.Name] = body
	}
	if _, ok := names["proj/frame.jpg"]; ok {
		t.Fatal("media entry kept")
	}
	if bytes.Contains(names["proj/s.jsonl"], []byte(encoded[:40])) || string(names["proj/notes.txt"]) != "plain" {
		t.Fatalf("entries = %q", names)
	}
	if _, ok := names["proj/"]; !ok {
		t.Fatal("directory entry dropped")
	}
}
