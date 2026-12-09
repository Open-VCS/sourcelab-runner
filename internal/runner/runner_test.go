package runner

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const repository = "b283c5e6-ffff-41f8-a421-18765101a930"
const delivery = "c283c5e6-ffff-41f8-a421-18765101a930"
const secret = "fixture-only-secret-not-an-instance-credential"

func fixture(t *testing.T) (Config, event) {
	t.Helper()
	dir := t.TempDir()
	c := Config{StateDirectory: filepath.Join(dir, "state"), SourceLabURL: "https://forge.example.test", LoreURL: "lores://forge.example.test/a/b",
		RepositoryID: repository, LoreRepositoryID: strings.Repeat("a", 32), Branches: []string{strings.Repeat("b", 32)},
		WebhookSecret: filepath.Join(dir, "sign"), StatusToken: filepath.Join(dir, "report")}
	for _, path := range []string{c.WebhookSecret, c.StatusToken} {
		if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := event{ID: delivery, Event: pinEvent, Repository: c.RepositoryID, Lore: c.LoreRepositoryID}
	e.Branch.ID = c.Branches[0]
	e.Branch.Revision, e.Branch.Previous = strings.Repeat("c", 64), strings.Repeat("d", 64)
	return c, e
}

func signedRequest(t *testing.T, e event, signedAt time.Time) *http.Request {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(b))
	stamp := strconv.FormatInt(signedAt.Unix(), 10)
	r.Header.Set("X-SourceLab-Delivery", e.ID)
	r.Header.Set("X-SourceLab-Event", e.Event)
	r.Header.Set("X-SourceLab-Timestamp", stamp)
	r.Header.Set("X-SourceLab-Signature", "sha256="+hex.EncodeToString(signature(secret, stamp, e.ID, b)))
	return r
}

func TestWebhookAuthenticatesScopeThenPersistsAndDeduplicates(t *testing.T) {
	c, e := fixture(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { q.lock.Close() }()
	if _, err := openQueue(c); err == nil {
		t.Fatal("second writer acquired queue")
	}
	s := &service{c: c, q: q, now: func() time.Time { return now }, wake: make(chan struct{}, 1)}
	deliver := func(r *http.Request, code int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.receive(w, r)
		if w.Code != code {
			t.Fatalf("code = %d, want %d", w.Code, code)
		}
	}
	bad := signedRequest(t, e, now)
	bad.Header.Set("X-SourceLab-Signature", "sha256="+strings.Repeat("0", 64))
	deliver(bad, http.StatusUnauthorized)
	deliver(signedRequest(t, e, now.Add(-6*time.Minute)), http.StatusUnauthorized)
	foreign := e
	foreign.Lore = strings.Repeat("e", 32)
	deliver(signedRequest(t, foreign, now), http.StatusForbidden)
	foreign = e
	foreign.Branch.ID = strings.Repeat("f", 32)
	deliver(signedRequest(t, foreign, now), http.StatusNoContent)
	ping := event{ID: delivery, Event: "ping", Repository: c.RepositoryID}
	deliver(signedRequest(t, ping, now), http.StatusNoContent)
	if len(q.rows) != 0 {
		t.Fatal("invalid or unrelated webhook enqueued work")
	}
	deliver(signedRequest(t, e, now), http.StatusAccepted)
	if err := q.lock.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	s.q = q
	deliver(signedRequest(t, e, now.Add(time.Second)), http.StatusAccepted)
	dup := e
	dup.ID = "feb9501f-1e17-4906-99d2-30bbf343e89d"
	deliver(signedRequest(t, dup, now), http.StatusAccepted)
	if len(q.rows) != 1 {
		t.Fatalf("duplicate pin persisted %d jobs", len(q.rows))
	}
	j, ok := q.next(now)
	if !ok || j.Revision != e.Branch.Revision {
		t.Fatalf("not the exact persisted pin: %+v", j)
	}
}

func TestStatusReportingRetriesBoundedlyAndDoesNotRedirect(t *testing.T) {
	c, e := fixture(t)
	var requests int
	statusCode := http.StatusTooManyRequests
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/api/v1/ci/revision-status" || r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("revision reporting request was misrouted")
		}
		var b map[string]string
		if json.NewDecoder(r.Body).Decode(&b) != nil || b["repository_id"] != e.Repository || b["branch_id"] != e.Branch.ID || b["revision"] != e.Branch.Revision || b["state"] != "success" {
			t.Error("revision report did not match exact pin")
		}
		w.Header().Set("Retry-After", "20")
		w.Header().Set("Location", "/never")
		w.WriteHeader(statusCode)
	}))
	defer target.Close()
	c.SourceLabURL = target.URL
	client := target.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	s := &service{c: c, client: client, logger: log.New(io.Discard, "", 0)}
	j := job{Branch: e.Branch.ID, Revision: e.Branch.Revision, State: "reporting", Result: "success"}
	now := time.Now()
	s.report(context.Background(), &j, now)
	if j.State != "reporting" || j.Attempts != 1 || !j.Next.Equal(now.Add(20*time.Second)) {
		t.Fatalf("backoff did not respect server response: %+v", j)
	}
	statusCode = http.StatusTemporaryRedirect
	s.report(context.Background(), &j, j.Next)
	if j.State != "report_failed" || j.Attempts != 2 || requests != 2 {
		t.Fatalf("unsafe or missing reporting result: %+v, requests=%d", j, requests)
	}
}

func TestDockerArgsKeepScopeAndIsolateOperatorCommand(t *testing.T) {
	c, _ := fixture(t)
	c.Image, c.MemoryMiB, c.WorkMiB, c.CPUs = "sha256:"+strings.Repeat("a", 64), 512, 128, 2
	c.Command = []string{"sh", "-c", "echo fixture; exit 0"}
	a := dockerBuildArgs(c, "/tmp/job/source", "fixture")
	for _, flag := range []string{"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--memory=512m", "--memory-swap=512m", "--user=65532:65532", "--pull=never", "--pids-limit=256", "--log-driver=none",
		"--mount=type=bind,src=/tmp/job/source,dst=/source,readonly,bind-recursive=disabled"} {
		if !slices.Contains(a, flag) {
			t.Errorf("missing isolation flag %s", flag)
		}
	}
	joined := strings.Join(a, " ")
	for _, bad := range []string{"/var/run/docker", "privileged", secret, "LORE_TOKEN=", "STATUS_TOKEN="} {
		if strings.Contains(joined, bad) {
			t.Errorf("unexpected Docker argv: %q", bad)
		}
	}
	if !slices.Equal(a[len(a)-len(c.Command):], c.Command) {
		t.Fatal("operator command not isolated in argv")
	}
}

func TestDurableQueueAdmitsAtMostSixteenPending(t *testing.T) {
	c, e := fixture(t)
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer q.lock.Close()
	now := time.Now()
	for i := range maxPending + 1 {
		e.ID = "c283c5e6-ffff-41f8-a421-18765101a9" + strconv.FormatUint(uint64(16+i), 16)
		e.Branch.Revision = strings.Repeat("a", 62) + strconv.FormatUint(uint64(16+i), 16)
		err := q.enqueue(e, now)
		if i == maxPending && !errors.Is(err, errQueueFull) || i < maxPending && err != nil {
			t.Fatalf("enqueue %d returned %v", i, err)
		}
	}
}

func TestInterruptedBuildReportsCancelledWithoutRerun(t *testing.T) {
	c, e := fixture(t)
	dir := t.TempDir()
	c.DockerBinary = filepath.Join(dir, "docker")
	c.DockerSocket = "/var/run/docker.sock"
	if err := os.WriteFile(c.DockerBinary, []byte("#!/bin/sh\nshift 4\ntest \"$1\" = rm\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
		}
		got <- b["state"]
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	c.SourceLabURL = target.URL
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := q.enqueue(e, now); err != nil {
		t.Fatal(err)
	}
	j, _ := q.next(now)
	j.State = "building"
	if err := q.replace(j); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(q.dir, j.key()+artifactSuffix)
	if err := os.WriteFile(orphan, []byte("archive not yet recorded"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := q.lock.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer q.lock.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &service{c: c, q: q, now: time.Now, client: target.Client(), logger: log.New(io.Discard, "", 0)}
	s.build = func(context.Context, Config, job, string, io.Writer) error {
		t.Error("recovered worker re-executed build")
		return errors.New("unexpected build")
	}
	finished := make(chan error, 1)
	go func() { finished <- s.work(ctx) }()
	select {
	case state := <-got:
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Errorf("partial archive survived interrupted build: %v", err)
		}
		if state != "cancelled" {
			t.Errorf("reported %q instead of cancelled", state)
		}
	case <-time.After(3 * time.Second):
		t.Error("interrupted job was not reported")
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
