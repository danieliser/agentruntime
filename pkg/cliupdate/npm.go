package cliupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultNPMRegistry is the public npm registry.
const DefaultNPMRegistry = "https://registry.npmjs.org"

// NPMRegistry reads a package's "latest" dist-tag.
type NPMRegistry struct {
	BaseURL string
	Client  *http.Client
}

// Latest returns the version the registry tags as latest.
func (r NPMRegistry) Latest(ctx context.Context, cli CLI) (string, error) {
	if cli.Package == "" {
		return "", fmt.Errorf("%s has no npm package", cli.Name)
	}
	base := strings.TrimRight(r.BaseURL, "/")
	if base == "" {
		base = DefaultNPMRegistry
	}
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+url.PathEscape(cli.Package)+"/latest", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry returned %s", response.Status)
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("decode registry response: %w", err)
	}
	if !ValidVersion(body.Version) {
		return "", fmt.Errorf("registry returned unusable version %q", body.Version)
	}
	return body.Version, nil
}
