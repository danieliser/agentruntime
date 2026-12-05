package cliupdate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNPMRegistryReadsLatestDistTag(t *testing.T) {
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"name":"@anthropic-ai/claude-code","version":"2.1.340"}`))
	}))
	defer server.Close()
	version, err := NPMRegistry{BaseURL: server.URL}.Latest(context.Background(), Registry()[0])
	if err != nil || version != "2.1.340" {
		t.Fatalf("latest = %q, %v", version, err)
	}
	if path != "/@anthropic-ai%2Fclaude-code/latest" {
		t.Fatalf("requested %s", path)
	}
}

func TestNPMRegistryRejectsBadResponses(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"status":  func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "nope", http.StatusBadGateway) },
		"version": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"version":"1.0.0 && rm"}`)) },
		"json":    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`not json`)) },
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(handler)
			defer server.Close()
			if _, err := (NPMRegistry{BaseURL: server.URL}).Latest(context.Background(), Registry()[1]); err == nil {
				t.Fatal("bad response accepted")
			}
		})
	}
	if _, err := (NPMRegistry{}).Latest(context.Background(), Registry()[2]); err == nil {
		t.Fatal("cursor has no package and must not be fetched")
	}
}
