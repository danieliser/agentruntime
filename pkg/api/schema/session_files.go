package schema

// SessionFile describes a regular file in a session's outputs directory.
type SessionFile struct {
	Path       string `json:"path"`
	ByteLength int64  `json:"byte_length"`
}
