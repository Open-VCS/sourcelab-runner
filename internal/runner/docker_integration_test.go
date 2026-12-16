package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDockerIntegrationBuild uses the production Docker command and artifact
// collector. The test only uses its own fixture source and disposable container.
func TestDockerIntegrationBuild(t *testing.T) {
	image := os.Getenv("SOURCELAB_TEST_DOCKER_IMAGE_ID")
	if image == "" {
		t.Skip("set SOURCELAB_TEST_DOCKER_IMAGE_ID to a preloaded image ID to run the real Docker test")
	}
	if !strings.HasPrefix(image, "sha256:") || !hexID(strings.TrimPrefix(image, "sha256:"), 64) {
		t.Fatal("SOURCELAB_TEST_DOCKER_IMAGE_ID must be a local sha256 image ID")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	socket := os.Getenv("SOURCELAB_TEST_DOCKER_SOCKET")
	if socket == "" {
		socket = "/var/run/docker.sock"
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	checkout := filepath.Join(dir, "source")
	for _, p := range []string{filepath.Join(state, "docker-config"), checkout} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const source = "read-only runner source fixture\n"
	path := filepath.Join(checkout, "input.txt")
	if err := os.WriteFile(path, []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Config{
		StateDirectory: state, DockerBinary: docker, DockerSocket: socket, Image: image,
		MemoryMiB: 256, WorkMiB: 64, CPUs: 1, ArtifactMiB: 4,
		Command: []string{"/bin/sh", "-ec", `
			test "$(id -u)" = 65532
			test "$(ls /sys/class/net)" = lo
			grep -Eq '^[^ ]+ /source [^ ]+ ro[, ]' /proc/mounts
			cp input.txt "$SOURCELAB_ARTIFACT_DIR/result.txt"
			printf '%s\n' 'runner-container-log'
		`},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := checkDocker(ctx, c); err != nil {
		t.Fatalf("Docker resource and image validation: %v", err)
	}
	if err := checkDockerVariables(ctx, c); err != nil {
		t.Fatalf("Docker pinned image failed the exact CI input capability probe: %v", err)
	}
	const masked = "non-public-test-fragment"
	const fileFirstLine = "private-test-file-line"
	c.jobVariables = []ciVariable{
		{Key: "MASKED_FIXTURE", Kind: "variable", Value: masked, Mask: true},
		{Key: "FILE_FIXTURE", Kind: "file", Value: fileFirstLine + "\nnext-private-line\n", Mask: true},
	}
	c.Command = []string{"/bin/sh", "-ec", c.Command[2] + `
		test "$(stat -c %a "$FILE_FIXTURE")" = 600
		test "$(stat -c %a "$(dirname "$FILE_FIXTURE")")" = 700
		test "$(wc -l < "$FILE_FIXTURE")" = 2
		test -n "$MASKED_FIXTURE"
		# Separate writes exercise the stream boundary. No browser/server
		# redaction is available in this test; the local bytes must be safe.
		printf %s "${MASKED_FIXTURE%-fragment}"
		sleep .05
		printf '%s\n' -fragment
		head -n 1 "$FILE_FIXTURE"
	`}
	var log bytes.Buffer
	mask := newMaskedLog(&log, c.jobVariables)
	if err := dockerBuild(ctx, c, job{ID: "real-engine-smoke"}, checkout, mask); err != nil {
		t.Fatalf("Docker execution: %v\n%s", err, log.String())
	}
	if err := mask.Close(); err != nil || strings.Contains(log.String(), masked) || strings.Contains(log.String(), fileFirstLine) || strings.Count(log.String(), "[MASKED]") != 2 {
		t.Fatal("Docker CI values reached the local log without correct masking")
	}
	if !strings.Contains(log.String(), "runner-container-log") {
		t.Fatalf("build log absent: %q", log.String())
	}
	capture, err := os.Open(filepath.Join(dir, artifactCapture))
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	var archive bytes.Buffer
	n, err := canonicalArtifacts(ctx, capture, &archive, 4096)
	if n != 1 || err != nil {
		t.Fatalf("canonical artifact count %d: %v", n, err)
	}
	r := tar.NewReader(&archive)
	h, err := r.Next()
	if err != nil || h.Name != "result.txt" || h.Mode != 0o644 {
		t.Fatalf("artifact header: %+v %v", h, err)
	}
	b, err := io.ReadAll(r)
	if err != nil || string(b) != source {
		t.Fatalf("artifact output %q: %v", b, err)
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected artifact entry: %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != source {
		t.Fatalf("source changed: %q %v", raw, err)
	}
	t.Run("deadline removes active container", func(t *testing.T) {
		c.ArtifactMiB, c.jobVariables, c.TimeoutSeconds = 0, nil, 15
		c.Command = []string{"/bin/sh", "-ec", "printf 'started\n'; sleep 60; printf 'unexpected completion\n'"}
		lease := job{ID: "timed-engine-smoke"}
		run, stop := context.WithTimeout(t.Context(), c.timeout())
		defer stop()
		var output bytes.Buffer
		err := dockerBuild(run, c, lease, checkout, &output)
		if err == nil || !errors.Is(run.Err(), context.DeadlineExceeded) || errors.Is(err, errDockerCleanup) ||
			!strings.Contains(output.String(), "started") || strings.Contains(output.String(), "unexpected completion") {
			t.Fatalf("deadline did not stop an active container cleanly: %v (%v), output %q", err, run.Err(), output.String())
		}
		c.Command = []string{"/bin/sh", "-ec", "printf 'next job\n'"}
		next, done := context.WithTimeout(t.Context(), 20*time.Second)
		defer done()
		output.Reset()
		if err := dockerBuild(next, c, lease, checkout, &output); err != nil || !strings.Contains(output.String(), "next job") {
			t.Fatalf("cleaned Docker slot could not run the next job: %v, output %q", err, output.String())
		}
	})
}
