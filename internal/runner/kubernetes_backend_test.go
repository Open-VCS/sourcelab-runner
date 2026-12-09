package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Open-VCS/sourcelab-runner/internal/kubernetesexecutor"
)

type stagedExecutorFunc func(context.Context, *kubernetesexecutor.StagedSource, kubernetesexecutor.LeaseCheck) (kubernetesexecutor.JobResult, error)

func (f stagedExecutorFunc) RunStaged(ctx context.Context, s *kubernetesexecutor.StagedSource, l kubernetesexecutor.LeaseCheck) (kubernetesexecutor.JobResult, error) {
	return f(ctx, s, l)
}

func TestKubernetesBackendChecksExactLeaseAndBoundSource(t *testing.T) {
	scratch := t.TempDir()
	checkout := filepath.Join(scratch, "checkout")
	if err := os.Mkdir(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, ".sourcelab-ci.yml"), []byte("version: 1\nsteps:\n  - [\"/bin/true\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(checkout, ".lore"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, ".lore", "data"), []byte("native credentials never in source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "outside"), []byte("outside native source"), 0600); err != nil {
		t.Fatal(err)
	}
	tokenfile := filepath.Join(scratch, "runner-token")
	if err := os.WriteFile(tokenfile, []byte(sharedRunnerTokenPrefix+strings.Repeat("x", 48)), 0600); err != nil {
		t.Fatal(err)
	}
	j := job{ID: "12345678-abcd-4321-abcd-123456789abc", Lease: "12345678-abcd-4321-abcd-123456789abd", RepositoryID: "12345678-abcd-4321-abcd-123456789abe",
		NativeID: strings.Repeat("a", 32), Branch: strings.Repeat("b", 32), Revision: strings.Repeat("c", 64)}
	var checks atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		err := json.NewDecoder(r.Body).Decode(&req)
		if err != nil || r.URL.Path != poolWorkerPath || req["action"] != "heartbeat" || req["id"] != j.ID || req["lease"] != j.Lease {
			t.Error("unexpected exact-lease request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if checks.Add(1) == 2 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	executor := stagedExecutorFunc(func(ctx context.Context, source *kubernetesexecutor.StagedSource, lease kubernetesexecutor.LeaseCheck) (kubernetesexecutor.JobResult, error) {
		if err := lease(ctx); err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(source)
		if err != nil || !bytes.Contains(b, []byte("version: 1")) || bytes.Contains(b, []byte("credentials")) || bytes.Contains(b, []byte("outside native source")) {
			t.Fatal("staged unexpected contents")
		}
		if err := lease(ctx); !errors.Is(err, errJobLeaseLost) {
			t.Fatalf("lease revocation not detected: %v", err)
		}
		return kubernetesexecutor.JobResult{}, errJobLeaseLost
	})
	s := &service{c: Config{SourceLabURL: server.URL, Trigger: sharedJobsTrigger, RepositoryPipeline: true, RunnerToken: tokenfile}, client: server.Client(),
		kubernetes: &kubernetesBackend{controller: executor, limits: kubernetesexecutor.SourceLimits{ArchiveBytes: 32 << 10, FileBytes: 16 << 10, Entries: 16}}}
	if err := s.buildKubernetes(t.Context(), j, checkout, scratch, io.Discard); !errors.Is(err, errJobLeaseLost) {
		t.Fatalf("unexpected result: %v", err)
	}
	leftovers, err := filepath.Glob(filepath.Join(scratch, "source-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("spool retained: %v", leftovers)
	}
	j.OutputCapability = managedOutputCapability
	if err := s.buildKubernetes(t.Context(), j, checkout, scratch, io.Discard); err == nil {
		t.Fatal("accepted unsupported output/scope")
	}
	j.OutputCapability = ""
	s.c.Trigger = serverPoolJobsTrigger
	if err := s.buildKubernetes(t.Context(), j, checkout, scratch, io.Discard); err == nil {
		t.Fatal("accepted non-shared job")
	}
}
