package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// answerKeyFile holds the key AgentD uses to identify question answers in
// control records. It lives in the data directory, never in the durable
// store or its events, so a stored digest cannot be checked against guesses
// (a PIN, a one-time code, yes or no) by anyone holding only the store or the
// event stream.
const answerKeyFile = "question-answer.key"

const answerKeySize = 32

// answerKeys keeps one key per data directory for the daemon's lifetime.
type answerKeys struct {
	once sync.Once
	key  []byte
}

// answersDigest identifies a set of answers for idempotency: the same
// answers give the same digest, while the digest reveals nothing that can be
// tested offline without the key.
func (s *Server) answersDigest(answers map[string][]string) string {
	s.answerKey.once.Do(func() { s.answerKey.key = loadAnswerKey(s.dataDir) })
	encoded, _ := json.Marshal(answers) // map keys marshal sorted
	mac := hmac.New(sha256.New, s.answerKey.key)
	mac.Write(encoded)
	return "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
}

// loadAnswerKey reads the data directory's key, creating it (0600) on first
// use. Without a usable file the key lives in memory only: answers stay
// unrecoverable, but a retry after a restart no longer matches its first
// attempt (it is refused as already answered instead of 200 idempotent).
func loadAnswerKey(dataDir string) []byte {
	if dataDir != "" {
		key, err := readOrCreateAnswerKey(filepath.Join(dataDir, answerKeyFile))
		if err == nil {
			return key
		}
		log.Printf("question answer key unavailable, using a key for this run only: %v", err)
	}
	key := make([]byte, answerKeySize)
	if _, err := rand.Read(key); err != nil {
		panic(fmt.Sprintf("question answer key: %v", err))
	}
	return key
}

func readOrCreateAnswerKey(path string) ([]byte, error) {
	if key, err := os.ReadFile(path); err == nil {
		if len(key) != answerKeySize {
			return nil, fmt.Errorf("%s holds %d bytes, want %d", path, len(key), answerKeySize)
		}
		return key, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	key := make([]byte, answerKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	// Write a temporary file and link it into place, so a concurrent reader
	// never sees a partial key and an existing key is never replaced.
	tmp, err := os.CreateTemp(filepath.Dir(path), answerKeyFile+".*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(key)
		if err == nil {
			err = tmp.Sync()
		}
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
	} else {
		_ = tmp.Close()
		return nil, err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return readOrCreateAnswerKey(path)
		}
		return nil, err
	}
	return key, nil
}
