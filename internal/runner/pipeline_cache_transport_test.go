package runner

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

func TestPipelineCacheTLSLeaseAndIntegrity(t *testing.T) {
	c, _ := fixture(t)
	c.Trigger, c.RepositoryPipeline, c.PipelineCache = sharedJobsTrigger, true, true
	secret := sharedRunnerTokenPrefix + strings.Repeat("z", 64)
	tmp := t.TempDir()
	c.RunnerToken = filepath.Join(tmp, "runner-token")
	if err := os.WriteFile(c.RunnerToken, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	j := job{
		ID: "cd62623d-eb11-4346-82d8-ac69cfc823d5", Lease: "9287819b-2ba0-4b1e-84ca-1b183f10b8ab",
		PipelineProtocol: pipeline.CacheProtocol, PipelineJob: "Lint", PipelineDigest: strings.Repeat("a", 64), CacheKeyDigest: pipeline.CacheKeyDigest("test-key"),
	}
	const contents = "local compiler input"
	raw := cacheArchiveFixture(t, 0o755, "compiler/cache.bin", contents)
	canonical, hash, err := packPipelineCache(t.Context(), bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	const (
		miss int32 = iota
		good
		wrongDigest
		tooLarge
	)
	var cases, requests atomic.Int32
	httpServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.URL.Path != poolWorkerPath+"/"+j.ID+"/cache" || req.URL.RawQuery != "" ||
			req.Header.Get("Authorization") != "Bearer "+secret || req.Header.Get("X-SourceLab-CI-Lease") != j.Lease {
			t.Error("cache transfer lacked the exact registered job and lease")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if req.Method == http.MethodPut {
			got, err := io.ReadAll(req.Body)
			if err != nil || !bytes.Equal(got, canonical) || req.Header.Get(pipelineCacheDigestHeader) != hash {
				t.Error("cache upload did not contain exact canonical bytes and digest")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if cases.Load() == miss {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set(pipelineCacheDigestHeader, hash)
		switch cases.Load() {
		case wrongDigest:
			w.Header().Set(pipelineCacheDigestHeader, strings.Repeat("c", 64))
		case tooLarge:
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, strings.Repeat("z", maxPipelineCacheArchive+1))
			return
		}
		_, _ = w.Write(canonical)
	}))
	defer httpServer.Close()
	c.SourceLabURL = httpServer.URL
	s := service{c: c, client: httpServer.Client()}
	if stage, err := s.loadPipelineCache(t.Context(), j, tmp); err != nil || stage != "" {
		t.Fatalf("clean cache miss = %q, %v", stage, err)
	}
	if err := s.savePipelineCache(t.Context(), j, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	cases.Store(good)
	stage, err := s.loadPipelineCache(t.Context(), j, tmp)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(stage, "compiler", "cache.bin"))
	if err != nil || string(data) != contents {
		t.Fatalf("wrong trusted cache content: %v", err)
	}
	cases.Store(wrongDigest)
	if stage, err := s.loadPipelineCache(t.Context(), j, tmp); err == nil || stage != "" {
		t.Fatal("cache staged despite a digest mismatch")
	}
	cases.Store(tooLarge)
	if stage, err := s.loadPipelineCache(t.Context(), j, tmp); err == nil || stage != "" {
		t.Fatal("cache staged an over-limit chunked body")
	}
	last := requests.Load()
	j.VariablesVersion = ciVariablesV1
	if stage, err := s.loadPipelineCache(t.Context(), j, tmp); err == nil || stage != "" || requests.Load() != last {
		t.Fatal("a managed-variable job reached the cache endpoint")
	}
}
