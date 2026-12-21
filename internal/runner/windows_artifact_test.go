package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsArtifactStagingUsesOriginalBoundedFile(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	want := []byte("tested contents")
	if err := tw.WriteHeader(&tar.Header{Name: "build.txt", Mode: 0644, Size: int64(len(want))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(want); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	open := func(t *testing.T) *os.File {
		t.Helper()
		f, err := os.CreateTemp(t.TempDir(), "original")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	f := open(t)
	if _, err := f.Write(buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := stageWindowsArtifact(t.Context(), f, dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest, artifactCapture))
	if err != nil || !bytes.Equal(got, buf.Bytes()) {
		t.Fatal("incorrect staged artifact", err)
	}
	if err := stageWindowsArtifact(t.Context(), f, dest); err == nil {
		t.Fatal("capture unexpectedly overwrote existing supervisor data")
	}
	for _, size := range []int64{0, 1023, managedArtifactLimit + 1} {
		f := open(t)
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		d := t.TempDir()
		if err := stageWindowsArtifact(t.Context(), f, d); !errors.Is(err, errArtifactExport) {
			t.Fatalf("size %d accepted: %v", size, err)
		}
		if _, err := os.Stat(filepath.Join(d, artifactCapture)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("out-of-range output touched private capture")
		}
	}
	cancelled, stop := context.WithCancel(t.Context())
	stop()
	if !errors.Is(stageWindowsArtifact(cancelled, f, t.TempDir()), context.Canceled) {
		t.Fatal("cancel not honored")
	}
}

func TestWindowsOutputIsStrictlyBilateral(t *testing.T) {
	c := Config{Executor: "windows-native", Trigger: serverJobsTrigger, RepositoryPipeline: true}
	j := job{PipelineProtocol: windowsPipelineProtocol, PipelineDigest: strings.Repeat("a", 64)}
	if !dedicatedWindowsJob(c, j) {
		t.Fatal("ordinary dedicated contract changed")
	}
	for _, capability := range []string{managedOutputCapability, windowsOutputProtocol, dagOutputCapability} {
		j.OutputCapability = capability
		if dedicatedWindowsJob(c, j) {
			t.Fatalf("accepted unrequested %q", capability)
		}
	}
	c.PublishLogs = true
	c.PublishArtifacts = true
	c.ArtifactMiB = 1
	j.OutputCapability = windowsOutputProtocol
	if !dedicatedWindowsJob(c, j) {
		t.Fatal("could not accept matching output capability")
	}
	if c.queueScopeSuffix() == (Config{Executor: "windows-native", Trigger: serverJobsTrigger, RepositoryPipeline: true}).queueScopeSuffix() {
		t.Fatal("output workers share journal with legacy")
	}
	j.OutputCapability = ""
	if dedicatedWindowsJob(c, j) {
		t.Fatal("accepted silent downgrade")
	}
	j.OutputCapability = windowsOutputProtocol
	for _, field := range []string{"variables", "cache", "pull-pipeline"} {
		other := j
		switch field {
		case "variables":
			other.VariablesVersion = 1
		case "cache":
			other.CacheKeyDigest = strings.Repeat("c", 64)
		case "pull-pipeline":
			other.PipelineProtocol = pipelineDAGV1
		}
		if dedicatedWindowsJob(c, other) {
			t.Fatal("invalid capability", field)
		}
	}
}
