package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestServerJobsChecksScopeBeforeDurableAdmission(t *testing.T) {
	repo := "8bb86d94-4b99-44e6-90c2-e304387f61a7"
	lease := "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f"
	secret := "sl_runner_" + strings.Repeat("x", 50)
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	native, branch, revision := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 64)
	var wrong atomic.Bool
	wrong.Store(true)
	h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/ci/runner-job" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("invalid runner request")
			w.WriteHeader(401)
			return
		}
		var fields map[string]string
		if json.NewDecoder(r.Body).Decode(&fields) != nil {
			t.Error("invalid JSON")
			w.WriteHeader(400)
			return
		}
		switch fields["action"] {
		case "claim":
			rid := repo
			if wrong.Load() {
				rid = lease
			}
			_ = json.NewEncoder(w).Encode(serverAssignment{ID: "e6cd17c1-cbe9-459a-a29d-71da183319f6", Lease: lease, RepositoryID: rid, NativeID: native, Branch: branch, Revision: revision})
		case "finish":
			if fields["lease"] != lease || fields["result"] != "success" {
				t.Error("wrong finish")
			}
			w.WriteHeader(204)
		default:
			t.Error("unexpected action")
			w.WriteHeader(400)
		}
	}))
	defer h.Close()
	c := Config{Trigger: "server_jobs", RepositoryID: repo, LoreRepositoryID: native, SourceLabURL: h.URL,
		LoreURL: "lores://localhost/repo", RunnerToken: f, StateDirectory: filepath.Join(t.TempDir(), "state")}
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer q.lock.Close()
	s := &service{c: c, q: q, client: h.Client(), now: time.Now}
	if err = s.claim(t.Context()); err == nil {
		t.Fatal("wrong repository assignment admitted")
	}
	if len(q.rows) != 0 {
		t.Fatal("invalid job persisted")
	}
	// Only the client controls this variable, and HTTP completion synchronizes
	// the previous read before the next claim is made.
	wrong.Store(false)
	if err = s.claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	j, ok := q.next(time.Now())
	if !ok || j.Revision != revision || j.Lease != lease || !strings.HasSuffix(j.key(), lease) {
		t.Fatalf("assignment not persisted: %+v", j)
	}
	j.Result = "success"
	s.reportServerJob(context.Background(), &j, time.Now())
	if j.State != "reported" {
		t.Fatalf("finish failed: %+v", j)
	}
}

func TestPoolWorkerLeaseLifecycleAndFailClosedAdmission(t *testing.T) {
	repo := "8bb86d94-4b99-44e6-90c2-e304387f61a7"
	lease := "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f"
	id := "e6cd17c1-cbe9-459a-a29d-71da183319f6"
	secret := "sl_pool_runner_" + strings.Repeat("x", 50)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	native, branch, revision := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 64)
	var variant atomic.Int32
	var calls atomic.Int32
	h := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v1/ci/pool-worker-job" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("pooled credential or request crossed the wrong endpoint")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var fields map[string]string
		if json.NewDecoder(r.Body).Decode(&fields) != nil {
			t.Error("invalid job JSON")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch fields["action"] {
		case "claim":
			a := serverAssignment{ID: id, Lease: lease, RepositoryID: repo, NativeID: native, Branch: branch, Revision: revision}
			switch variant.Load() {
			case 1:
				a.RepositoryID = lease
			case 2:
				a.NativeID = branch
			case 3:
				a.Branch = strings.Repeat("0", 32)
			case 4:
				a.Revision = "latest"
			case 5:
				a.OutputCapability = managedOutputCapability
			case 6:
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(a)
		case "heartbeat", "finish":
			if fields["id"] != id || fields["lease"] != lease || (fields["action"] == "finish" && fields["result"] != "success") {
				t.Error("incorrect attempt/lease on job update")
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unsupported pool action")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer h.Close()

	c := Config{Trigger: "server_pool_jobs", RepositoryID: repo, LoreRepositoryID: native, SourceLabURL: h.URL,
		LoreURL: "lores://localhost/repo", RunnerToken: token, StateDirectory: filepath.Join(t.TempDir(), "state")}
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer q.lock.Close()
	s := &service{c: c, q: q, client: h.Client(), now: time.Now}
	for invalid := int32(1); invalid <= 5; invalid++ {
		variant.Store(invalid)
		if err := s.claim(t.Context()); err == nil || len(q.rows) != 0 {
			t.Fatalf("invalid assignment %d was not rejected before persistence: %v", invalid, err)
		}
	}
	variant.Store(6)
	if err := s.claim(t.Context()); !errors.Is(err, errNoServerJob) {
		t.Fatalf("idle claim: %v", err)
	}
	variant.Store(0)
	if err := s.claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	j, ok := q.next(time.Now())
	if !ok || j.ID != id || j.Lease != lease || j.Branch != branch || j.Revision != revision || j.OutputCapability != "" {
		t.Fatalf("assignment is not the requested exact pin: %+v", j)
	}
	if err := s.callJobAPI(t.Context(), "heartbeat", id, lease, "", nil); err != nil {
		t.Fatal(err)
	}
	j.Result = "success"
	s.reportServerJob(t.Context(), &j, time.Now())
	if j.State != "reported" {
		t.Fatalf("finish failed: %+v", j)
	}

	before := calls.Load()
	if err := s.uploadJobOutput(t.Context(), &j, "log", []byte("private fixture log")); err == nil || calls.Load() != before {
		t.Fatal("pool mode attempted to upload a capability it does not have")
	}
	if err := os.WriteFile(token, []byte("sl_runner_"+strings.Repeat("x", 50)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.claim(t.Context()); !errors.Is(err, errWorkerRevoked) || calls.Load() != before {
		t.Fatalf("legacy credential crossed the pooled endpoint: %v", err)
	}
	if err := q.lock.Close(); err != nil {
		t.Fatal(err)
	}
	c.Trigger = "server_jobs"
	if legacyQueue, err := openQueue(c); err == nil {
		legacyQueue.lock.Close()
		t.Fatal("legacy worker could replay pooled state")
	}
}
