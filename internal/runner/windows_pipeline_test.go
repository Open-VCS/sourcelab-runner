package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

func TestWindowsActionPlanAndSequence(t *testing.T) {
	cfg := Config{Executor: "windows-native", Trigger: serverJobsTrigger, RepositoryPipeline: true, Windows: &WindowsNativeConfig{Actions: map[string][]string{"build": {"operator.exe", "fixed args"}, "test": {"test.exe"}}}}
	dir := t.TempDir()
	for _, tc := range []struct {
		name, raw          string
		wrongDigest, valid bool
	}{
		{"ordered", "version: 1\nsteps: [[build], [test]]", false, true},
		{"unknown last", "version: 1\nsteps: [[build], [cook]]", false, false},
		{"args forbidden", "version: 1\nsteps: [[build, target]]", false, false},
		{"path forbidden", "version: 1\nsteps: [[./build]]", false, false},
		{"alias case", "version: 1\nsteps: [[Build]]", false, false},
		{"digest mismatch", "version: 1\nsteps: [[build]]", true, false},
		{"DAG unsupported", "version: 2\nstages: [build]\njobs:\n  task:\n    stage: build\n    steps: [[build]]", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, pipeline.Filename), []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256([]byte(tc.raw))
			if tc.wrongDigest {
				digest[0] ^= 1
			}
			commands, err := resolveWindowsWorkload(cfg, job{PipelineProtocol: windowsPipelineProtocol, PipelineDigest: hex.EncodeToString(digest[:])}, dir)
			if tc.valid {
				if err != nil || !reflect.DeepEqual(commands, [][]string{{"operator.exe", "fixed args"}, {"test.exe"}}) {
					t.Fatalf("commands=%q err=%v", commands, err)
				}
			} else if err == nil || commands != nil {
				t.Fatalf("partially accepted plan %q: %v", commands, err)
			}
		})
	}
	sentinel := errors.New("build failed")
	calls := 0
	if err := runWindowsCommands(t.Context(), [][]string{{"a"}, {"b"}}, io.Discard, func([]string) error { calls++; return sentinel }); !errors.Is(err, sentinel) || calls != 1 {
		t.Fatal("later step ran after failure", err, calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls = 0
	if err := runWindowsCommands(ctx, [][]string{{"a"}, {"b"}}, io.Discard, func([]string) error { calls++; cancel(); return nil }); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatal("later step ran after cancellation", err, calls)
	}
}
func TestWindowsNegotiatedClaimAndLifecycle(t *testing.T) {
	c := Config{Executor: "windows-native", Trigger: serverJobsTrigger, RepositoryPipeline: true, RepositoryID: "8bb86d94-4b99-44e6-90c2-e304387f61a7", LoreRepositoryID: strings.Repeat("a", 32), StateDirectory: filepath.Join(t.TempDir(), "state"), RunnerToken: filepath.Join(t.TempDir(), "token")}
	token := "sl_runner_" + strings.Repeat("x", 50)
	if err := os.WriteFile(c.RunnerToken, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	a := serverAssignment{ID: "e6cd17c1-cbe9-459a-a29d-71da183319f6", Lease: "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f", RepositoryID: c.RepositoryID, NativeID: c.LoreRepositoryID, Branch: strings.Repeat("b", 32), Revision: strings.Repeat("c", 64), PipelineProtocol: windowsPipelineProtocol, PipelineDigest: strings.Repeat("d", 64)}
	var n atomic.Int32
	h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != legacyWorkerPath || r.Header.Get(windowsPipelineHeader) != "1" || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("wrong worker scope/negotiation")
		}
		var v map[string]string
		if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if v["action"] != "claim" {
			if v["id"] != a.ID || v["lease"] != a.Lease {
				t.Error("incorrect lease")
			}
			w.WriteHeader(204)
			return
		}
		rsp := a
		switch n.Add(1) {
		case 1:
			rsp.PipelineProtocol = ""
			rsp.PipelineDigest = "" // old server
		case 2:
			rsp.PipelineProtocol = pipelineDAGV1
		case 3:
			rsp.OutputCapability = managedOutputCapability
		case 4:
			rsp.VariablesVersion = 1
		case 5:
			rsp.PipelineDigest = ""
		}
		_ = json.NewEncoder(w).Encode(rsp)
	}))
	defer h.Close()
	c.SourceLabURL = h.URL
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer q.lock.Close()
	s := service{c: c, q: q, client: h.Client(), now: time.Now, native: inertDedicatedNative{}}
	for i := 0; i < 5; i++ {
		if err := s.claim(t.Context()); err == nil || len(q.rows) != 0 {
			t.Fatalf("accepted unsupported server response %d", i)
		}
	}
	if err := s.claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	j, ok := q.next(time.Now())
	if !ok || j.PipelineDigest != a.PipelineDigest || j.Revision != a.Revision {
		t.Fatal("missing bound assignment")
	}
	if err := s.callJobAPI(t.Context(), "heartbeat", j.ID, j.Lease, "", nil); err != nil {
		t.Fatal(err)
	}
	j.Result = "success"
	s.reportServerJob(t.Context(), &j, time.Now())
	if j.State != "reported" {
		t.Fatal(j.State)
	}
}
