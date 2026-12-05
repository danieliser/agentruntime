package durable

import "context"

// PurgeCounts are the durable rows a session purge removed, or would remove.
type PurgeCounts struct {
	Sessions    int64 `json:"sessions"`
	Generations int64 `json:"generations"`
	Events      int64 `json:"events"`
	Receipts    int64 `json:"receipts"`
}

// SessionPurger removes every durable row of one terminal session: its
// events, generations, terminal receipts and the session itself. A live
// session is refused with CodeInvalidState. dryRun counts without deleting.
type SessionPurger interface {
	PurgeSession(ctx context.Context, sessionID string, dryRun bool) (PurgeCounts, error)
}

// ReclaimReport describes one storage space reclaim.
type ReclaimReport struct {
	// Mode is "vacuum" (file rebuilt), "incremental" (free pages released)
	// or "deferred" (nothing released; the store was not idle).
	Mode        string `json:"mode"`
	BytesBefore int64  `json:"bytes_before"`
	BytesAfter  int64  `json:"bytes_after"`
}

// SpaceReclaimer returns freed database pages to the file system. A full
// reclaim may rebuild the database and must run only while no session is
// live; otherwise only an incremental release is attempted.
type SpaceReclaimer interface {
	ReclaimSpace(ctx context.Context, full bool) (ReclaimReport, error)
}

// StoredMediaReport summarizes a rewrite of stored records into marker form.
type StoredMediaReport struct {
	Sessions int64 `json:"sessions"`
	Events   int64 `json:"events"`
	Payloads int64 `json:"payloads"`
}

// MediaRewriter rewrites stored event raw bytes and payloads with redact,
// which returns the new bytes and the number of payloads it replaced.
type MediaRewriter interface {
	RewriteStoredMedia(ctx context.Context, redact func([]byte) ([]byte, int)) (StoredMediaReport, error)
}
