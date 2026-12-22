package api

import (
	"os"
	"path/filepath"
	"testing"
)

// The answer digest keeps idempotency working, across a restart too, while
// its key stays out of the durable store.
func TestAnswerDigestIsKeyedAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	first, restarted, other := &Server{dataDir: dir}, &Server{dataDir: dir}, &Server{dataDir: t.TempDir()}
	pin := map[string][]string{"pin": {"1234"}}
	same := first.answersDigest(pin)
	if same != first.answersDigest(map[string][]string{"pin": {"1234"}}) {
		t.Fatal("the same answers gave different digests")
	}
	if same == first.answersDigest(map[string][]string{"pin": {"1235"}}) {
		t.Fatal("different answers gave the same digest")
	}
	if restarted.answersDigest(pin) != same {
		t.Fatal("a retry after a restart no longer matches")
	}
	if other.answersDigest(pin) == same {
		t.Fatal("another data directory's key gave the same digest")
	}
	info, err := os.Stat(filepath.Join(dir, answerKeyFile))
	if err != nil || info.Mode().Perm() != 0o600 || info.Size() != answerKeySize {
		t.Fatalf("key file %v %v", info, err)
	}
	if (&Server{}).answersDigest(pin) == same {
		t.Fatal("the in-memory key matched the stored one")
	}
}
