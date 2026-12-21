package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestProtectedWindowsOutputsRetrySameAttemptAndNeverUploadFailedArtifact(t *testing.T) {
	dir := t.TempDir()
	c := Config{Executor: "windows-native", Trigger: serverJobsTrigger, RepositoryPipeline: true, PublishLogs: true, PublishArtifacts: true, RunnerToken: filepath.Join(dir, "token")}
	token := "sl_runner_" + strings.Repeat("a", 50)
	if e := os.WriteFile(c.RunnerToken, []byte(token), 0600); e != nil {
		t.Fatal(e)
	}
	raw := []byte("fixture")
	j := job{ID: "ad42eccc-8a98-4628-b8fc-db1da14f66a0", Lease: "83dc5423-cbbb-477a-a93a-f91f08f03f6f", Revision: strings.Repeat("2", 64), Branch: strings.Repeat("1", 32), PipelineProtocol: windowsPipelineProtocol, OutputCapability: windowsOutputProtocol, PipelineDigest: strings.Repeat("3", 64), ArtifactBytes: int64(len(raw)), ArtifactSHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
	var logCalls, artCalls atomic.Int32
	var stale atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-SourceLab-CI-Lease") != j.Lease || r.Header.Get(windowsPipelineHeader) != "1" || r.Header.Get(windowsOutputHeader) != windowsOutputProtocol || r.Header.Get("X-SourceLab-CI-Revision") != j.Revision || r.Header.Get("X-SourceLab-CI-Pipeline-Digest") != j.PipelineDigest {
			t.Error("output lost job/lease/pin binding")
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(data, raw) {
			t.Error("retry changed payload")
		}
		switch r.URL.Path {
		case legacyWorkerPath + "/" + j.ID + "/output/log":
			n := logCalls.Add(1)
			if stale.Load() {
				w.WriteHeader(409)
				return
			}
			if n == 1 {
				w.WriteHeader(503)
				return
			}
		case legacyWorkerPath + "/" + j.ID + "/output/artifact":
			artCalls.Add(1)
		default:
			t.Error("unexpected endpoint", r.URL.Path)
		}
		w.WriteHeader(204)
	}))
	defer server.Close()
	c.SourceLabURL = server.URL
	s := service{c: c, q: &queue{dir: dir}, client: server.Client()}
	for _, ext := range []string{".log", artifactSuffix} {
		if err := os.WriteFile(filepath.Join(dir, j.key()+ext), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.publishCompletedJobOutputs(t.Context(), &j, "success"); err != nil || logCalls.Load() != 2 || artCalls.Load() != 1 {
		t.Fatal("unable to retry same output and publish both", err)
	}
	if err := s.publishCompletedJobOutputs(t.Context(), &j, "failure"); err != nil || artCalls.Load() != 1 {
		t.Fatal("failed attempt exposed an artifact", err)
	}
	stale.Store(true)
	before := logCalls.Load()
	if err := s.publishCompletedJobOutputs(t.Context(), &j, "failure"); err == nil || logCalls.Load() != before+1 || artCalls.Load() != 1 {
		t.Fatal("stale lease retried", err)
	}
	stale.Store(false)
	noArtifact := j
	noArtifact.ArtifactBytes = 0
	if err := s.publishCompletedJobOutputs(t.Context(), &noArtifact, "success"); err == nil {
		t.Fatal("successful run silently dropped mandatory archive")
	}
	before = logCalls.Load()
	if err := s.publishCompletedJobOutputs(t.Context(), &j, "cancelled"); err == nil || logCalls.Load() != before || artCalls.Load() != 1 {
		t.Fatal("cancelled job published", err)
	}
}
