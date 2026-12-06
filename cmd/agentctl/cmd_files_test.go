package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFilesAndGetUseBearerAndKeepDownloadBytes(t *testing.T) {
	const fileBody = "test\x00file"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("request did not include token")
		}
		switch r.URL.Path {
		case "/api/v1/sessions/fixture/files":
			_, _ = w.Write([]byte(`{"data":[{"path":"nested/result %.txt","byte_length":9}]}`))
		case "/api/v1/sessions/fixture/files/nested/result %.txt":
			_, _ = w.Write([]byte(fileBody))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx, output := commandContext(server, true)
	if err := cmdFiles(ctx, []string{"fixture"}); err != nil || !strings.Contains(output.String(), "nested/result %.txt") {
		t.Fatalf("list: %q, %v", output.String(), err)
	}
	destination := filepath.Join(t.TempDir(), "local-result")
	if err := cmdGet(ctx, []string{"fixture", "nested/result %.txt", "-o", destination}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(destination)
	if err != nil || string(body) != fileBody {
		t.Fatalf("download: %q, %v", body, err)
	}
}
