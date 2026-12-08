package mediaredact

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

const ReferenceSourceType = "agentd_media"

// DiscardedSourceType and DiscardedPrefix mark a payload of a session that
// asked for its media not to be kept. The marker names the SHA-256 and carries
// no path, because nothing fetchable remains after the session.
const (
	DiscardedSourceType = "agentd_discarded"
	DiscardedPrefix     = "agentd-discarded:"
)

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
var digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func ValidDigest(digest string) bool { return digestPattern.MatchString(digest) }

func SessionDir(dataDir, sessionID string) string {
	return filepath.Join(dataDir, "session-data", sessionID)
}

// Externalize stores each payload before returning a record that refers to it.
// All references are relative to the session directory.
func Externalize(raw []byte, dataDir, sessionID string) ([]byte, error) {
	return storeMedia(raw, dataDir, sessionID, false)
}

// Discard is Externalize for a session whose media is deleted when it ends: the
// payload is still written for use during the session, but the returned record
// holds a discarded marker instead of a reference to it.
func Discard(raw []byte, dataDir, sessionID string) ([]byte, error) {
	return storeMedia(raw, dataDir, sessionID, true)
}

// Discarded is the record Discard returns, without writing any media files.
func Discarded(raw []byte) ([]byte, bool) {
	r := &redactor{discard: true, store: func(payload, []byte) error { return nil }}
	out, count := transform(raw, r)
	return out, count > 0
}

func storeMedia(raw []byte, dataDir, sessionID string, discard bool) ([]byte, error) {
	if !mayContainReferenceMedia(raw) {
		return raw, nil
	}
	if !sessionIDPattern.MatchString(sessionID) || dataDir == "" {
		return nil, errors.New("invalid media storage location")
	}
	dir := filepath.Join(SessionDir(dataDir, sessionID), "media")
	r := &redactor{discard: discard, store: func(found payload, body []byte) error {
		return writeBlob(dir, found.sha256, body)
	}}
	out, _ := transform(raw, r)
	if r.err != nil {
		return nil, fmt.Errorf("store session media: %w", r.err)
	}
	return out, nil
}

// References computes the persisted form for comparison with a historical
// record without writing any media files.
func References(raw []byte) ([]byte, bool) {
	r := &redactor{store: func(payload, []byte) error { return nil }}
	out, count := transform(raw, r)
	return out, count > 0
}

func mayContainReferenceMedia(raw []byte) bool {
	return MayContainMedia(raw) || bytes.Contains(raw, []byte("input_audio")) ||
		bytes.Contains(raw, []byte("file_data")) || bytes.Contains(raw, []byte("inlineData"))
}

func (p payload) reference() string {
	return "agentd-media:media/" + p.sha256 + ";type=" + p.mediaType +
		";bytes=" + strconv.Itoa(p.length) + ";sha256=" + p.sha256
}

func (p payload) discarded() string {
	return DiscardedPrefix + p.mediaType + ";bytes=" + strconv.Itoa(p.length) + ";sha256=" + p.sha256
}

// Link publishes a complete blob atomically. Concurrent writers of identical
// content race to publish the same digest and leave one file behind.
func writeBlob(dir, digest string, body []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	target := filepath.Join(dir, digest)
	if info, err := os.Lstat(target); err == nil {
		if !info.Mode().IsRegular() || info.Size() != int64(len(body)) {
			return errors.New("existing media blob has unexpected type or size")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	staged, err := os.CreateTemp(dir, ".media-*")
	if err != nil {
		return err
	}
	defer os.Remove(staged.Name())
	if _, err := staged.Write(body); err != nil {
		return errors.Join(err, staged.Close())
	}
	if err := errors.Join(staged.Sync(), staged.Close()); err != nil {
		return err
	}
	if err := os.Link(staged.Name(), target); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(parent.Sync(), parent.Close())
}
