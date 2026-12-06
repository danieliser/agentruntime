package sqlite

import "context"

// FinishedSessionStorage measures request manifests and event bodies without
// reading their payloads into memory. Shared database overhead is excluded.
func (store *Store) FinishedSessionStorage(ctx context.Context) (map[string]int64, error) {
	const op = "finished_session_storage"
	rows, err := store.db.QueryContext(ctx, `
		SELECT sessions.id,
		       length(CAST(sessions.request_manifest_json AS BLOB)) +
		       COALESCE(SUM(length(events.raw) + COALESCE(length(CAST(events.payload_json AS BLOB)), 0)), 0)
		FROM sessions
		LEFT JOIN events ON events.session_id = sessions.id
		WHERE sessions.state IN `+terminalStates+`
		GROUP BY sessions.id`)
	if err != nil {
		return nil, storageError(op, "query stored payload sizes", err)
	}
	defer rows.Close()
	sizes := make(map[string]int64)
	for rows.Next() {
		var id string
		var size int64
		if err := rows.Scan(&id, &size); err != nil {
			return nil, storageError(op, "read session size", err)
		}
		sizes[id] = size
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(op, "iterate session sizes", err)
	}
	return sizes, nil
}
