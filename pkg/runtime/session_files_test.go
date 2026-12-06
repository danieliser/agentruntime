package runtime

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/danieliser/agentruntime/pkg/api/schema"
)

func TestDockerSessionFileMounts(t *testing.T) {
	root := t.TempDir()
	config, err := dockerSessionFiles(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, test := range []struct{ dir, env, mode string }{
		{"outputs", outputsEnv, "rw"},
		{"media", mediaEnv, "ro"},
	} {
		mount := config.mounts[i]
		if mount.Host != filepath.Join(root, test.dir) || mount.Container != "/agentd/"+test.dir || mount.Mode != test.mode || config.env[test.env] != mount.Container {
			t.Fatalf("mount=%+v env=%v", mount, config.env)
		}
		if info, err := os.Stat(mount.Host); err != nil || !info.IsDir() {
			t.Fatalf("mount source: %v, %v", info, err)
		}
	}
	if _, err := dockerSessionFiles(root, []schema.Mount{{Container: "/agentd/./media"}}); err == nil {
		t.Fatal("accepted conflicting caller mount")
	}
}

func TestLocalSessionFilesPersistAcrossSpawns(t *testing.T) {
	root := t.TempDir()
	dirs, err := prepareSessionFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirs.media, "fixture"), []byte("saved media"), 0o600); err != nil {
		t.Fatal(err)
	}
	local := NewLocalRuntime()
	for _, command := range []string{
		`cat "$AGENTD_MEDIA_DIR/fixture" > "$AGENTD_OUTPUTS_DIR/result"`,
		`test "$(cat "$AGENTD_OUTPUTS_DIR/result")" = "saved media" && cmp "$AGENTD_MEDIA_DIR/fixture" "$AGENTD_OUTPUTS_DIR/result"`,
	} {
		handle, err := local.Spawn(testContext(t), SpawnConfig{SessionFilesDir: root, Cmd: []string{"/bin/sh", "-c", command}})
		if err != nil {
			t.Fatal(err)
		}
		go io.Copy(io.Discard, handle.Stdout())
		stderr, err := io.ReadAll(handle.Stderr())
		if err != nil {
			t.Fatal(err)
		}
		if result := <-handle.Wait(); result.Err != nil || result.Code != 0 {
			t.Fatalf("exit=%+v stderr=%s", result, stderr)
		}
	}
}
