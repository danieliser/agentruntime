package client

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"

	"github.com/danieliser/agentruntime/pkg/api/schema"
)

func (c *Client) ListSessionFiles(ctx context.Context, sessionID string) ([]schema.SessionFile, error) {
	request, err := c.newRequest(ctx, http.MethodGet, v1SessionPath(sessionID)+"/files", nil)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data []schema.SessionFile `json:"data"`
	}
	if err := c.doJSON(request, &envelope); err != nil {
		return nil, err
	}
	return envelope.Data, nil
}

// OpenSessionFile streams a session output. The caller closes the result.
func (c *Client) OpenSessionFile(ctx context.Context, sessionID, path string) (io.ReadCloser, error) {
	if !fs.ValidPath(path) || path == "." || strings.ContainsAny(path, "\\:\x00") {
		return nil, fmt.Errorf("invalid session file path")
	}
	segments := strings.Split(path, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	request, err := c.newRequest(ctx, http.MethodGet, v1SessionPath(sessionID)+"/files/"+strings.Join(segments, "/"), nil)
	if err != nil {
		return nil, err
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		message, err := io.ReadAll(io.LimitReader(response.Body, 4096))
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("request failed with status %s: %s", response.Status, strings.TrimSpace(string(message)))
	}
	return response.Body, nil
}
