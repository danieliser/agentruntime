package mediaredact

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func mediaLine(t *testing.T) (string, string) {
	t.Helper()
	encoded := base64.StdEncoding.EncodeToString(syntheticPNG(1500))
	return encoded, `{"message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encoded + `"}}]}}` + "\n"
}

func TestRedactTreeNeverFollowsSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink semantics differ")
	}
	encoded, line := mediaLine(t)
	outside := t.TempDir()
	victim := filepath.Join(outside, "host.jsonl")
	victimMedia := filepath.Join(outside, "host.png")
	if err := os.WriteFile(victim, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victimMedia, syntheticPNG(600), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	for name, target := range map[string]string{"s.jsonl": victim, "frame.png": victimMedia, "linked-dir": outside} {
		if err := os.Symlink(target, filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RedactTree(home, ModeTranscript, true); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(victim); !bytes.Contains(data, []byte(encoded[:64])) {
		t.Fatal("a symlink inside the tree redirected a rewrite outside it")
	}
	if _, err := os.Stat(victimMedia); err != nil {
		t.Fatalf("a symlink inside the tree redirected a removal outside it: %v", err)
	}
	// A symlinked root is refused, not followed.
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if _, err := RedactTree(link, ModeTranscript, true); err == nil {
		t.Fatal("symlinked root accepted")
	}
	if data, _ := os.ReadFile(victim); !bytes.Contains(data, []byte(encoded[:64])) {
		t.Fatal("symlinked root was followed")
	}
	if _, err := RewriteFile(filepath.Join(home, "s.jsonl"), ModeRecord); err == nil {
		t.Fatal("RewriteFile followed a symlink")
	}
}

func TestRewriteFileRedactsEveryHardLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hard links differ")
	}
	encoded, line := mediaLine(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "a.jsonl")
	if err := os.WriteFile(first, []byte(line+"{\"type\":\"assistant\"}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(t.TempDir(), "b.jsonl")
	if err := os.Link(first, second); err != nil {
		t.Skipf("hard link unavailable: %v", err)
	}
	report, err := RewriteFile(first, ModeTranscript)
	if err != nil || report.FilesRewritten != 1 {
		t.Fatalf("report = %+v, %v", report, err)
	}
	for _, path := range []string{first, second} {
		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, []byte(encoded[:64])) || !strings.HasSuffix(string(data), "{\"type\":\"assistant\"}\n") {
			t.Fatalf("%s = %q, %v", path, data, err)
		}
	}
	if info, _ := os.Stat(first); info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v", info.Mode())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

func TestFilterTarStreamsLargeEntries(t *testing.T) {
	big := bytes.Repeat([]byte("plain text, not media\n"), 400000) // ~8.8 MB
	var input bytes.Buffer
	writer := tar.NewWriter(&input)
	if err := writer.WriteHeader(&tar.Header{Name: "big.txt", Mode: 0o600, Size: int64(len(big)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(big); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	report, err := FilterTar(&output, &input, ModeTranscript)
	if err != nil || report.FilesRewritten != 0 || report.FilesRemoved != 0 {
		t.Fatalf("report = %+v, %v", report, err)
	}
	reader := tar.NewReader(&output)
	if _, err := reader.Next(); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(reader)
	if !bytes.Equal(got, big) {
		t.Fatal("large entry changed")
	}
}
