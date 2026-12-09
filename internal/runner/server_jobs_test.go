package runner

import (
	"context"
	"encoding/json"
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
