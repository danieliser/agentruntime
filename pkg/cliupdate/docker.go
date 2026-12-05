package cliupdate

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// DockerCLI implements Images with the docker command, like the runtime.
type DockerCLI struct {
	// Host is DOCKER_HOST; empty uses the local daemon.
	Host         string
	BuildTimeout time.Duration
	SmokeTimeout time.Duration
	// Command overrides the docker binary (tests).
	Command string
}

func (d DockerCLI) run(ctx context.Context, timeout time.Duration, stdin string, args ...string) (string, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := d.Command
	if command == "" {
		command = "docker"
	}
	cmd := exec.CommandContext(ctx, command, args...)
	if d.Host != "" {
		cmd.Env = append(os.Environ(), "DOCKER_HOST="+d.Host)
	}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 1500 {
			detail = "…" + detail[len(detail)-1500:]
		}
		if detail == "" {
			return "", fmt.Errorf("docker %s: %w", args[0], err)
		}
		return "", fmt.Errorf("docker %s: %w: %s", args[0], err, detail)
	}
	return stdout.String(), nil
}

// Inspect reads an image's ID and labels.
func (d DockerCLI) Inspect(ctx context.Context, ref string) (ImageInfo, error) {
	raw, err := d.run(ctx, 0, "", "image", "inspect", ref)
	if err != nil {
		return ImageInfo{}, err
	}
	var inspected []struct {
		ID     string `json:"Id"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal([]byte(raw), &inspected); err != nil || len(inspected) != 1 || inspected[0].ID == "" {
		return ImageInfo{}, fmt.Errorf("decode image %s", ref)
	}
	return ImageInfo{Ref: ref, ID: inspected[0].ID, Labels: inspected[0].Config.Labels}, nil
}

// CLIVersion runs `<binary> --version` in a throwaway container with no
// network and parses the version it prints.
func (d DockerCLI) CLIVersion(ctx context.Context, ref, binary string) (string, error) {
	timeout := d.SmokeTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	name := "agentd-cli-smoke-" + randomSuffix()
	out, err := d.run(ctx, timeout, "", "run", "--rm", "--pull", "never", "--network", "none", "--name", name, "--entrypoint", binary, ref, "--version")
	if err != nil {
		// A timed-out run can leave the container behind; it would pin the image.
		_, _ = d.run(context.Background(), 0, "", "rm", "-f", name)
		return "", err
	}
	version, ok := ParseVersion(out)
	if !ok {
		return "", fmt.Errorf("unrecognized %s --version output %q", binary, strings.TrimSpace(out))
	}
	return version, nil
}

// OverlayDockerfile installs the given npm packages over a release image.
// Package names come from the registry and versions are validated, so the
// arguments need no quoting.
func OverlayDockerfile(base string, packages []string) string {
	return fmt.Sprintf("FROM %s\nUSER root\nRUN npm install --global --no-audit --no-fund %s \\\n    && npm cache clean --force\nUSER agent\n",
		base, strings.Join(packages, " "))
}

// Build builds an overlay from a Dockerfile on stdin, with no build context.
func (d DockerCLI) Build(ctx context.Context, build Build, labels map[string]string, packages []string) error {
	if len(packages) == 0 {
		return fmt.Errorf("nothing to install")
	}
	for _, pkg := range packages {
		name, version, ok := strings.Cut(strings.TrimPrefix(pkg, "@"), "@")
		if !ok || name == "" || !ValidVersion(version) || strings.ContainsAny(pkg, " \t\r\n'\"\\;&|$`") {
			return fmt.Errorf("refusing package argument %q", pkg)
		}
	}
	timeout := d.BuildTimeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	args := []string{"build", "--pull=false", "-t", build.Tag}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "--label", key+"="+labels[key])
	}
	args = append(args, "-")
	_, err := d.run(ctx, timeout, OverlayDockerfile(build.Base.Ref, packages), args...)
	return err
}

// ListAuto lists overlay images this updater built.
func (d DockerCLI) ListAuto(ctx context.Context) ([]ImageInfo, error) {
	raw, err := d.run(ctx, 0, "", "image", "ls", "--no-trunc", "--filter", "label="+LabelAuto+"=true", "--format", "{{.Repository}}:{{.Tag}} {{.ID}}")
	if err != nil {
		return nil, err
	}
	var images []ImageInfo
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		ref, id, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || strings.Contains(ref, "<none>") {
			continue
		}
		images = append(images, ImageInfo{Ref: ref, ID: id})
	}
	return images, nil
}

// Tag points dst at src.
func (d DockerCLI) Tag(ctx context.Context, src, dst string) error {
	_, err := d.run(ctx, 0, "", "tag", src, dst)
	return err
}

// ContainerImages lists the image reference and image ID of every container.
// A container removed between the listing and the inspection is skipped.
func (d DockerCLI) ContainerImages(ctx context.Context) (map[string]bool, error) {
	raw, err := d.run(ctx, 0, "", "ps", "-a", "--no-trunc", "--format", "{{.ID}} {{.Image}}")
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		id, image, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		used[image] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return used, nil
	}
	raw, err = d.run(ctx, 0, "", append([]string{"inspect", "--format", "{{.Image}}"}, ids...)...)
	if err != nil {
		// Inspect one at a time so a vanished container does not hide the rest.
		var parts []string
		for _, id := range ids {
			out, err := d.run(ctx, 0, "", "inspect", "--format", "{{.Image}}", id)
			if err != nil {
				if still, listErr := d.run(ctx, 0, "", "ps", "-a", "-q", "--no-trunc", "--filter", "id="+id); listErr == nil && strings.TrimSpace(still) == "" {
					continue // removed since the listing
				}
				return nil, err
			}
			parts = append(parts, out)
		}
		raw = strings.Join(parts, "\n")
	}
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			used[line] = true
		}
	}
	return used, nil
}

// Remove untags an image. It never forces, so Docker refuses images that a
// container still uses.
func (d DockerCLI) Remove(ctx context.Context, ref string) error {
	_, err := d.run(ctx, 0, "", "image", "rm", ref)
	return err
}

func randomSuffix() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}
