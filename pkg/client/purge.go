package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/danieliser/agentruntime/pkg/durable"
	"github.com/danieliser/agentruntime/pkg/runtime"
)

// PurgeRequest selects terminal sessions to purge: either explicit IDs or
// every terminal session last updated before a time, or a tag. Exactly one is set.
type PurgeRequest struct {
	Tag    string     `json:"tag,omitempty"`
	IDs    []string   `json:"ids,omitempty"`
	Before *time.Time `json:"before,omitempty"`
	DryRun bool       `json:"dry_run,omitempty"`
	// Reclaim defaults to true on the server; set it to false to skip
	// returning freed database pages to the file system.
	Reclaim *bool `json:"reclaim,omitempty"`
}

// PurgedPath is one file or directory AgentD removed (or would remove).
type PurgedPath struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// SessionPurgeResult reports one session. Status is purged, would_purge,
// conflict (still live), not_found or failed.
type SessionPurgeResult struct {
	SessionID string                     `json:"session_id"`
	Status    string                     `json:"status"`
	Error     string                     `json:"error,omitempty"`
	Records   durable.PurgeCounts        `json:"records"`
	Files     []PurgedPath               `json:"files"`
	Runtime   runtime.SessionPurgeReport `json:"runtime"`
	// DiscardMedia says the session's media was already deleted when it ended.
	DiscardMedia bool `json:"discard_media,omitempty"`
}

// PurgeReport is the server's account of a purge.
type PurgeReport struct {
	DryRun       bool                   `json:"dry_run"`
	Sessions     []SessionPurgeResult   `json:"sessions"`
	Orphans      []PurgedPath           `json:"orphans,omitempty"`
	Purged       int                    `json:"purged"`
	Conflicts    int                    `json:"conflicts"`
	NotFound     int                    `json:"not_found"`
	Failed       int                    `json:"failed"`
	FilesRemoved int                    `json:"files_removed"`
	BytesRemoved int64                  `json:"bytes_removed"`
	Reclaim      *durable.ReclaimReport `json:"reclaim,omitempty"`
	ReclaimError string                 `json:"reclaim_error,omitempty"`
}

// PurgeSession removes every stored trace of one terminal session through
// DELETE /api/v1/sessions/{id}. A live session is refused with 409.
func (c *Client) PurgeSession(ctx context.Context, sessionID string, dryRun bool) (*PurgeReport, error) {
	path := v1SessionPath(sessionID)
	if dryRun {
		path += "?dry_run=true"
	}
	request, err := c.newRequest(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return nil, err
	}
	return c.doPurge(request)
}

// PurgeSessions purges by ID list, tag, or cutoff through POST
// /api/v1/sessions/purge. Live and unknown sessions are reported per session
// rather than failing the request. When any session fails, the report is
// returned together with an error.
func (c *Client) PurgeSessions(ctx context.Context, purge PurgeRequest) (*PurgeReport, error) {
	request, err := c.newJSONRequest(ctx, http.MethodPost, "/api/v1/sessions/purge", purge)
	if err != nil {
		return nil, err
	}
	return c.doPurge(request)
}

func (c *Client) doPurge(request *http.Request) (*PurgeReport, error) {
	response, err := c.httpClient().Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data *PurgeReport `json:"data"`
	}
	_ = json.Unmarshal(body, &envelope)
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		if envelope.Data == nil {
			return nil, fmt.Errorf("decode response: missing purge report")
		}
		return envelope.Data, nil
	}
	failure := fmt.Errorf("request failed with status %s: %s", response.Status, strings.TrimSpace(string(limitBytes(body, 4096))))
	return envelope.Data, failure
}

func limitBytes(body []byte, limit int) []byte {
	if len(body) > limit {
		return body[:limit]
	}
	return body
}
