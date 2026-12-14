package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublishJobOutputScopesBothFilesToCurrentLease(t *testing.T) {
	dir := t.TempDir()
	secret := strings.Repeat("x", 32)
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	j := job{ID: "ad42eccc-8a98-4628-b8fc-db1da14f66a0", Lease: "83dc5423-cbbb-477a-a93a-f91f08f03f6f",
		Branch: strings.Repeat("1", 32), Revision: strings.Repeat("2", 64)}
	log := []byte(strings.Repeat("a", managedLogLimit) + "latest useful line")
	artifact := []byte("normalized test artifact")
	sha := sha256.Sum256(artifact)
	j.ArtifactBytes, j.ArtifactSHA256 = int64(len(artifact)), hex.EncodeToString(sha[:])
	for ext, data := range map[string][]byte{".log": log, artifactSuffix: artifact} {
		if err := os.WriteFile(filepath.Join(dir, j.key()+ext), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "PUT" || r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("X-SourceLab-CI-Lease") != j.Lease {
			t.Error("output request did not use exact job lease and registered credentials")
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		switch r.URL.Path {
		case "/api/v1/ci/runner-job/" + j.ID + "/output/log":
			if len(b) != managedLogLimit || !bytes.HasPrefix(b, []byte("[Earlier output omitted;")) || !bytes.HasSuffix(b, []byte("latest useful line")) {
				t.Error("log not correctly bounded")
			}
		case "/api/v1/ci/runner-job/" + j.ID + "/output/artifact":
			if !bytes.Equal(b, artifact) {
				t.Error("unexpected artifact bytes")
			}
		default:
			t.Error("output escaped exact job route")
		}
		w.WriteHeader(204)
	}))
	defer h.Close()
	s := service{c: Config{SourceLabURL: h.URL, RunnerToken: token}, q: &queue{dir: dir}, client: h.Client()}
	if err := s.publishJobOutputs(t.Context(), &j); err != nil || calls.Load() != 0 {
		t.Fatal("managed output must be opt-in", err)
	}
	s.c.PublishLogs, s.c.PublishArtifacts = true, true
	if err := s.publishJobOutputs(t.Context(), &j); err != nil || calls.Load() != 2 {
		t.Fatal("both scoped uploads must succeed", err)
	}
	j.ArtifactSHA256 = strings.Repeat("0", 64)
	if err := s.publishJobOutputs(t.Context(), &j); err == nil || calls.Load() != 3 {
		t.Fatal("mismatched artifact must not be sent")
	}
}

func TestManagedOutputRejectsNonregularInputsAndOversizeArtifact(t *testing.T) {
	dir := t.TempDir()
	artifact := filepath.Join(dir, "archive")
	if err := os.WriteFile(artifact, []byte("large content"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readManagedOutput(artifact, 4, false); err == nil {
		t.Fatal("oversized artifact accepted")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(artifact, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readManagedOutput(link, 100, false); err == nil {
		t.Fatal("symlink accepted")
	}
}

func TestNamedPipelineManagedOutputUsesOnlyNegotiatedLease(t *testing.T) {
	c, _ := fixture(t)
	c.Trigger, c.RepositoryPipeline, c.PublishLogs = sharedJobsTrigger, true, true
	token := sharedRunnerTokenPrefix + strings.Repeat("z", 64)
	c.RunnerToken = filepath.Join(t.TempDir(), "runner-token")
	if err := os.WriteFile(c.RunnerToken, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	j := job{ID: "e6cd17c1-cbe9-459a-a29d-71da183319f6", Lease: "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f",
		PipelineProtocol: pipelineDAGV1, PipelineJob: "Lint", PipelineDigest: strings.Repeat("a", 64), OutputCapability: dagOutputCapability}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != poolWorkerPath+"/"+j.ID+"/output/log" ||
			r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-SourceLab-CI-Lease") != j.Lease {
			t.Error("output used an invalid worker path or lease")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != "isolated job log" {
			t.Error("output bytes were not delivered intact")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c.SourceLabURL = srv.URL
	s := &service{c: c, client: srv.Client()}
	if err := s.uploadJobOutput(t.Context(), &j, "log", []byte("isolated job log")); err != nil {
		t.Fatal(err)
	}
	stale := j
	stale.OutputCapability = ""
	if err := s.uploadJobOutput(t.Context(), &stale, "log", []byte("unnegotiated")); err == nil {
		t.Fatal("unnegotiated job could upload")
	}
	vars := []ciVariable{{Key: "SECRET", Kind: "variable", Value: "fixture-value"}}
	j.VariablesVersion = ciVariablesV1
	if _, err := checkoutCIVariables(j, sharedCheckout{serverAssignment: serverAssignment{VariablesVersion: ciVariablesV1}, Variables: &vars}); err == nil {
		t.Fatal("negotiated output accepted injected variables")
	}
}

func TestManagedOutputSnapshotDoesNotIncludeConcurrentAppend(t *testing.T) {
	reader := strings.NewReader("first snapshot\nnext generation\n")
	const first = "first snapshot\n"
	snapshot, err := readManagedOutputWindow(reader, int64(len(first)), managedLogLimit, true)
	if err != nil || string(snapshot) != first {
		t.Fatalf("snapshot crossed its original boundary: %q, %v", snapshot, err)
	}
	if _, err := readManagedOutputWindow(reader, int64(reader.Len()+1), managedLogLimit, true); err == nil {
		t.Fatal("truncated file accepted as a complete snapshot")
	}
	snapshot, err = readManagedOutputWindow(reader, reader.Size(), managedLogLimit, true)
	if err != nil || string(snapshot) != "first snapshot\nnext generation\n" {
		t.Fatalf("later bounded snapshot missed appended bytes: %q, %v", snapshot, err)
	}
}

func TestLiveJobLogPublishesDistinctBoundedOffsetsOnCurrentLease(t *testing.T) {
	c, _ := fixture(t)
	c.Trigger, c.RepositoryPipeline, c.PublishLogs, c.PublishLiveLogs = sharedJobsTrigger, true, true, true
	dir := t.TempDir()
	c.RunnerToken = filepath.Join(dir, "token")
	secret := sharedRunnerTokenPrefix + strings.Repeat("9", 64)
	if err := os.WriteFile(c.RunnerToken, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	j := job{ID: "e6cd17c1-cbe9-459a-a29d-71da183319f6", Lease: "2dbb68b3-ac1c-4344-b0d2-bc15558e4a0f",
		PipelineProtocol: pipelineDAGV1, PipelineJob: "Lint", PipelineDigest: strings.Repeat("a", 64), OutputCapability: dagOutputCapability}
	logPath := filepath.Join(dir, j.key()+".log")
	const old, appended = "first retained line\n", "second retained line\n"
	if err := os.WriteFile(logPath, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	tails := make(chan string, 3)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != poolWorkerPath+"/"+j.ID+"/output/live-log" ||
			r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("X-SourceLab-CI-Lease") != j.Lease {
			t.Error("live log escaped its registered lease or route")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("X-SourceLab-CI-Log-Offset") != strconv.Itoa(len(body)) {
			t.Error("log content did not match its captured offset", err)
		}
		tails <- string(body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c.SourceLabURL = srv.URL
	s := &service{c: c, q: &queue{dir: dir}, client: srv.Client()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.publishLiveJobLog(ctx, j, 100*time.Millisecond)
	}()
	read := func(expected string) {
		t.Helper()
		select {
		case next := <-tails:
			if next != expected {
				t.Fatalf("unexpected snapshot: %q", next)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for snapshot")
		}
	}
	read(old)
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(appended); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	read(old + appended)
	cancel()
	<-done
}
