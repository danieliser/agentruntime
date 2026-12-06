package runtime

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/danieliser/agentruntime/pkg/api/schema"
)

const (
	outputsEnv = "AGENTD_OUTPUTS_DIR"
	mediaEnv   = "AGENTD_MEDIA_DIR"
)

type sessionFileDirs struct {
	outputs string
	media   string
}

func prepareSessionFiles(root string) (sessionFileDirs, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return sessionFileDirs{}, err
	}
	dirs := sessionFileDirs{outputs: filepath.Join(root, "outputs"), media: filepath.Join(root, "media")}
	for _, dir := range []string{dirs.outputs, dirs.media} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return sessionFileDirs{}, err
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return sessionFileDirs{}, err
		}
		if !info.IsDir() {
			return sessionFileDirs{}, fmt.Errorf("session file directory is not a directory: %s", dir)
		}
	}
	return dirs, nil
}

type dockerSessionFileConfig struct {
	mounts []schema.Mount
	env    map[string]string
}

func dockerSessionFiles(root string, mounts []schema.Mount) (dockerSessionFileConfig, error) {
	if root == "" {
		return dockerSessionFileConfig{}, nil
	}
	for _, mount := range mounts {
		target := path.Clean(mount.Container)
		if target == "/" || target == "/agentd" || strings.HasPrefix(target, "/agentd/") {
			return dockerSessionFileConfig{}, fmt.Errorf("mount overlaps reserved session file path /agentd: %s", target)
		}
	}
	dirs, err := prepareSessionFiles(root)
	if err != nil {
		return dockerSessionFileConfig{}, err
	}
	const outputsTarget, mediaTarget = "/agentd/outputs", "/agentd/media"
	return dockerSessionFileConfig{
		mounts: []schema.Mount{
			{Host: dirs.outputs, Container: outputsTarget, Mode: "rw"},
			{Host: dirs.media, Container: mediaTarget, Mode: "ro"},
		},
		env: map[string]string{outputsEnv: outputsTarget, mediaEnv: mediaTarget},
	}, nil
}
