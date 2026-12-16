package runner

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Open-VCS/sourcelab-runner/pipeline"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSharedCheckoutPinsAllNativeInputs(t *testing.T) {
	c := Config{Trigger: sharedJobsTrigger, SourceLabURL: "https://ci.example.com", LoreURL: "lores://native.example.com:41337/"}
	j := job{ID: "e6cd17c1-cbe9-459a-a29d-71da183319f6", Lease: "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f",
		RepositoryID: "8bb86d94-4b99-44e6-90c2-e304387f61a7", NativeID: strings.Repeat("a", 32), Branch: strings.Repeat("b", 32), Revision: strings.Repeat("c", 64)}
	a := sharedCheckout{serverAssignment: serverAssignment{ID: j.ID, Lease: j.Lease, RepositoryID: j.RepositoryID, NativeID: j.NativeID, Branch: j.Branch, Revision: j.Revision}, Path: "owner/my-repo", Token: strings.Repeat("x", 72)}
	got, err := sharedCheckoutConfig(c, j, a)
	if err != nil || got.LoreURL != "lores://native.example.com:41337/owner/my-repo" || got.LoreRepositoryID != j.NativeID || got.LoreToken != "" {
		t.Fatal("pinned checkout not resolved")
	}
	for _, tc := range []struct {
		name   string
		change func(*sharedCheckout)
	}{
		{"id", func(a *sharedCheckout) { a.ID = j.Lease }},
		{"lease", func(a *sharedCheckout) { a.Lease = j.ID }},
		{"web repo", func(a *sharedCheckout) { a.RepositoryID = j.ID }},
		{"native repo", func(a *sharedCheckout) { a.NativeID = j.Branch }},
		{"branch", func(a *sharedCheckout) { a.Branch = j.NativeID }},
		{"revision", func(a *sharedCheckout) { a.Revision = strings.Repeat("d", 64) }},
		{"output", func(a *sharedCheckout) { a.OutputCapability = "output" }},
		{"empty path", func(a *sharedCheckout) { a.Path = "" }},
		{"dot traversal", func(a *sharedCheckout) { a.Path = "owner/.." }},
		{"encoded traversal", func(a *sharedCheckout) { a.Path = "owner/%2e%2e" }},
		{"URL injection", func(a *sharedCheckout) { a.Path = "//other.example.com/my-repo" }},
		{"query injection", func(a *sharedCheckout) { a.Path = "owner/my-repo?login=no" }},
		{"secret format", func(a *sharedCheckout) { a.Token += "\n" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modified := a
			tc.change(&modified)
			if _, err := sharedCheckoutConfig(c, j, modified); err == nil {
				t.Fatal("accepted bad checkout")
			}
		})
	}
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"lores://native.example.com:41337", true},
		{"lore://127.0.0.1:41337", true},
		{"lore://[::1]:41337", true},
		{"lore://localhost:41337", false},
		{"lore://192.168.1.1:41337", false},
		{"lore://[::1%zone]:41337", false},
		{"lore://127.0.0.1:41337/path", false},
	} {
		if sharedNativeOrigin(tc.url) != tc.want {
			t.Errorf("unexpected authority decision: %s", tc.url)
		}
	}
}

func TestSharedClientClaimsPersistentlyButFetchesCredentialSeparately(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("shared runner checkout requires Linux")
	}
	a := sharedCheckout{serverAssignment: serverAssignment{
		ID: "e6cd17c1-cbe9-459a-a29d-71da183319f6", Lease: "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f",
		RepositoryID: "8bb86d94-4b99-44e6-90c2-e304387f61a7", NativeID: strings.Repeat("a", 32), Branch: strings.Repeat("b", 32), Revision: strings.Repeat("c", 64),
	}, Path: "owner/repository", Token: "sentinel-" + strings.Repeat("s", 90)}
	secret := sharedRunnerTokenPrefix + strings.Repeat("z", 64)
	f := filepath.Join(t.TempDir(), "worker-key")
	if err := os.WriteFile(f, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var x map[string]string
		if r.URL.Path != poolWorkerPath || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+secret || json.NewDecoder(r.Body).Decode(&x) != nil {
			t.Error("unexpected worker request")
			w.WriteHeader(400)
			return
		}
		switch x["action"] {
		case "claim":
			if len(x) != 4 || x["executor"] != "docker" || x["os"] != "linux" || x["arch"] != runtime.GOARCH {
				t.Error("shared claim did not advertise the actual executor and machine")
				w.WriteHeader(400)
				return
			}
			// Unknown credential-shaped fields in an assignment never become
			// durable data. Only the separate checkout action consumes one.
			_ = json.NewEncoder(w).Encode(a)
		case "checkout":
			if len(x) != 3 || x["id"] != a.ID || x["lease"] != a.Lease {
				t.Error("checkout request was not bound to its minimal lease parameters")
				w.WriteHeader(400)
				return
			}
			_ = json.NewEncoder(w).Encode(a)
		default:
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()
	c := Config{Trigger: sharedJobsTrigger, SourceLabURL: srv.URL, LoreURL: "lores://authority.example", StateDirectory: filepath.Join(t.TempDir(), "state"), RunnerToken: f}
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	s := service{c: c, q: q, client: srv.Client(), now: time.Now}
	if err := s.claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	j, ok := q.next(time.Now())
	if !ok || j.RepositoryID != a.RepositoryID || j.NativeID != a.NativeID {
		t.Fatal("native pin missing after lease claim")
	}
	var r sharedCheckout
	if err := s.callJobAPI(t.Context(), "checkout", j.ID, j.Lease, "", &r); err != nil {
		t.Fatal(err)
	}
	if _, err := sharedCheckoutConfig(c, j, r); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(c.StateDirectory, j.key()+".json"))
	if err != nil || strings.Contains(string(b), a.Token) || strings.Contains(string(b), a.Path) || strings.Contains(string(b), secret) {
		t.Fatal("checkout response became durable")
	}
	if err := q.lock.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer q.lock.Close()
	got, ok := q.next(time.Now())
	if !ok || got.NativeID != j.NativeID || got.RepositoryID != j.RepositoryID {
		t.Fatal("receipt lost pin across restart")
	}
	s.c.Trigger = serverPoolJobsTrigger
	if err := s.callJobAPI(context.Background(), "checkout", j.ID, j.Lease, "", &r); !errors.Is(err, errWorkerRevoked) {
		t.Fatal("repository pool accepted shared worker token")
	}
}

func TestSharedConfigRequiresExplicitOptInWithoutReusableCheckoutCredential(t *testing.T) {
	c, _ := fixture(t)
	c.Trigger, c.RepositoryID, c.LoreRepositoryID, c.Branches = sharedJobsTrigger, "", "", nil
	c.LoreURL, c.StatusToken, c.WebhookSecret = "lores://lore.example", "", ""
	c.RunnerToken, c.CheckoutCredentialDirectory = "/run/example/worker", "/run/example/credentials"
	c.LoreBinary, c.DockerBinary, c.DockerSocket = "/opt/lore/lore", "/usr/bin/docker", "/run/user/1000/docker.sock"
	c.Image, c.RepositoryPipeline = "sha256:"+strings.Repeat("a", 64), true
	c.TimeoutSeconds, c.MemoryMiB, c.WorkMiB, c.CPUs = 120, 512, 128, 1
	if err := c.validate(); err != nil {
		t.Fatalf("valid shared config rejected: %v", err)
	}
	enabled := c
	enabled.PublishLogs = true
	if err := enabled.validate(); err != nil {
		t.Fatalf("safe opt-in shared Docker output rejected: %v", err)
	}
	for _, edit := range []func(*Config){
		func(c *Config) { c.LoreToken = "/etc/reusable" },
		func(c *Config) { c.RepositoryID = repository },
		func(c *Config) { c.LoreRepositoryID = strings.Repeat("a", 32) },
		func(c *Config) { c.LoreURL += "/some/repo" },
		func(c *Config) { c.LoreAuthURL = "http://127.0.0.1:8080" },
		func(c *Config) { c.CheckoutCredentialDirectory = "" },
		func(c *Config) { c.CheckoutCredentialDirectory = "/run/example/../credentials" },
		func(c *Config) { c.PublishLogs = true; c.RepositoryPipeline = false; c.Command = []string{"operator"} },
		func(c *Config) { c.Command = []string{"operator", "command"} },
	} {
		wrong := c
		edit(&wrong)
		if err := wrong.validate(); err == nil {
			t.Fatal("accepted invalid shared configuration")
		}
	}
}

func TestSharedCheckoutNegotiatesVariableInputsWithoutPersistingThem(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("shared Docker runner requires Linux")
	}
	input := []ciVariable{{Key: "PAYLOAD", Kind: "file", Value: strings.Repeat("fixture ", 900), Mask: true}}
	claim := serverAssignment{VariablesVersion: ciVariablesV1, ID: "e6cd17c1-cbe9-459a-a29d-71da183319f6", Lease: "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f", RepositoryID: "8bb86d94-4b99-44e6-90c2-e304387f61a7", NativeID: strings.Repeat("a", 32), Branch: strings.Repeat("b", 32), Revision: strings.Repeat("c", 64)}
	checkout := sharedCheckout{serverAssignment: claim, Path: "owner/repo", Token: strings.Repeat("t", 64), Variables: &input}
	runnerToken := sharedRunnerTokenPrefix + strings.Repeat("r", 64)
	key := filepath.Join(t.TempDir(), "runner-token")
	if err := os.WriteFile(key, []byte(runnerToken), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["variables_version"] != float64(ciVariablesV1) || r.Header.Get("Authorization") != "Bearer "+runnerToken {
			t.Error("capability or authenticated request missing")
			w.WriteHeader(400)
			return
		}
		switch request["action"] {
		case "claim":
			if request["executor"] != "docker" {
				t.Error("unsupported executor advertised as Docker")
			}
			_ = json.NewEncoder(w).Encode(claim)
		case "checkout":
			if request["id"] != checkout.ID || request["lease"] != checkout.Lease {
				t.Error("checkout omitted current lease")
			}
			_ = json.NewEncoder(w).Encode(checkout)
		default:
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()
	c := Config{Trigger: sharedJobsTrigger, SourceLabURL: srv.URL, LoreURL: "lores://authority.example", StateDirectory: filepath.Join(t.TempDir(), "state"), RunnerToken: key}
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer q.lock.Close()
	s := service{c: c, q: q, client: srv.Client(), now: time.Now, variablesV1: true}
	if err := s.claim(t.Context()); err != nil {
		t.Fatal(err)
	}
	j, ok := q.next(time.Now())
	if !ok || j.VariablesVersion != ciVariablesV1 {
		t.Fatal("negotiated job capability was not recorded")
	}
	var response sharedCheckout
	if err := s.callJobAPIWithVariables(t.Context(), "checkout", j.ID, j.Lease, "", &response, j.VariablesVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := sharedCheckoutConfig(c, j, response); err != nil {
		t.Fatal(err)
	}
	if vars, err := checkoutCIVariables(j, response); err != nil || len(vars) != 1 || vars[0].Value != input[0].Value {
		t.Fatal("negotiated checkout variables missing")
	}
	for _, bad := range []sharedCheckout{
		{serverAssignment: claim},
		{serverAssignment: serverAssignment{VariablesVersion: 0}, Variables: &input},
	} {
		if _, err := checkoutCIVariables(j, bad); err == nil {
			t.Fatal("accepted downgrade or missing payload for a variable job")
		}
	}
	b, err := os.ReadFile(filepath.Join(c.StateDirectory, j.key()+".json"))
	if err != nil || strings.Contains(string(b), "PAYLOAD") || strings.Contains(string(b), checkout.Token) || strings.Contains(string(b), "fixture ") {
		t.Fatal("secret material entered lease receipt")
	}
}

func TestSharedVariableProbeDowngradesOnlyUnassignedClaimsOnOlderServer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("shared Docker worker requires Linux")
	}
	key := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(key, []byte(sharedRunnerTokenPrefix+strings.Repeat("s", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := make(chan bool, 3)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var fields map[string]any
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
			t.Error("invalid request")
			w.WriteHeader(400)
			return
		}
		_, v1 := fields["variables_version"]
		calls <- v1
		if v1 {
			w.WriteHeader(422)
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	s := service{c: Config{SourceLabURL: srv.URL, Trigger: sharedJobsTrigger, RunnerToken: key}, client: srv.Client(), variablesV1: true}
	if err := s.claim(t.Context()); err != errNoServerJob || s.variablesV1 || len(calls) != 2 || !<-calls || <-calls {
		t.Fatal("a v1-capable worker cannot safely keep claiming on a legacy server")
	}
	var checkout sharedCheckout
	if err := s.callJobAPIWithVariables(t.Context(), "checkout", "e6cd17c1-cbe9-459a-a29d-71da183319f6", "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f", "", &checkout, ciVariablesV1); err == nil || len(calls) != 0 {
		t.Fatal("a v1 checkout was downgraded")
	}
}

func TestDAGRunnerNegotiatesAndDurablyBindsCheckout(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("shared runner checkout requires Linux")
	}
	secret := sharedRunnerTokenPrefix + strings.Repeat("z", 64)
	token := filepath.Join(t.TempDir(), "worker-key")
	if err := os.WriteFile(token, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	a := serverAssignment{
		ID: "e6cd17c1-cbe9-459a-a29d-71da183319f6", Lease: "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f",
		RepositoryID: "8bb86d94-4b99-44e6-90c2-e304387f61a7", NativeID: strings.Repeat("a", 32), Branch: strings.Repeat("b", 32),
		Revision: strings.Repeat("c", 64), PipelineProtocol: pipelineDAGV1, PipelineJob: "Compile", PipelineDigest: strings.Repeat("d", 64),
	}
	cases := []struct {
		name      string
		oldServer bool
		approval  bool
		change    func(*serverAssignment)
	}{
		{name: "exact pinned assignment"},
		{name: "exact approval pinned across restart", approval: true},
		{name: "unsupported server", oldServer: true},
		{name: "unexpected downgrade assignment", oldServer: true, change: func(v *serverAssignment) {
			v.PipelineProtocol = pipelineDAGV1
			v.PipelineJob = a.PipelineJob
			v.PipelineDigest = a.PipelineDigest
		}},
		{name: "partial metadata", change: func(v *serverAssignment) { v.PipelineDigest = "" }},
		{name: "unsupported protocol", change: func(v *serverAssignment) { v.PipelineProtocol = "dag-v2" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expected := a
			if tc.approval {
				expected.PipelineProtocol = pipeline.DAGApprovalProtocol
				expected.PipelineApproval = "4b9f7c7b-dcda-45d4-9e9c-45ed3fb231ba"
			}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]string
				if r.URL.Path != poolWorkerPath || r.Header.Get("Authorization") != "Bearer "+secret || json.NewDecoder(r.Body).Decode(&request) != nil || request["action"] != "claim" {
					t.Error("unexpected worker request")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				v := expected
				if request["pipeline_protocol"] == pipelineDAGV1 && r.Header.Get(pipeline.DAGApprovalHeader) != pipeline.DAGApprovalHeaderValue {
					t.Error("named worker did not advertise approval support")
				}
				if request["pipeline_protocol"] == "" && r.Header.Get(pipeline.DAGApprovalHeader) != "" {
					t.Error("legacy worker retry still advertises a named protocol")
				}
				if tc.oldServer {
					if request["pipeline_protocol"] != "" {
						w.WriteHeader(http.StatusUnprocessableEntity)
						return
					}
					v.PipelineProtocol, v.PipelineJob, v.PipelineDigest = "", "", ""
				} else if request["pipeline_protocol"] != pipelineDAGV1 {
					t.Error("runner did not offer named jobs")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.change != nil {
					tc.change(&v)
				}
				_ = json.NewEncoder(w).Encode(v)
			}))
			defer srv.Close()
			c := Config{Trigger: sharedJobsTrigger, SourceLabURL: srv.URL, LoreURL: "lores://native.example.test", StateDirectory: filepath.Join(t.TempDir(), "state"), RunnerToken: token, RepositoryPipeline: true}
			q, err := openQueue(c)
			if err != nil {
				t.Fatal(err)
			}
			defer q.lock.Close()
			s := &service{c: c, q: q, client: srv.Client(), now: time.Now}
			err = s.claim(t.Context())
			if tc.change != nil {
				if err == nil || len(q.rows) != 0 {
					t.Fatal("invalid assignment admitted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := q.lock.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openQueue(c)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.lock.Close()
			j, ok := reopened.next(time.Now())
			if !ok || j.Revision != a.Revision {
				t.Fatal("exact pin missing after restart")
			}
			if tc.oldServer {
				if !s.dagUnsupported || j.PipelineProtocol != "" || j.PipelineJob != "" || j.PipelineDigest != "" {
					t.Fatal("legacy assignment failed to stay legacy")
				}
				return
			}
			if j.PipelineProtocol != expected.PipelineProtocol || j.PipelineJob != a.PipelineJob || j.PipelineDigest != a.PipelineDigest || j.PipelineApproval != expected.PipelineApproval {
				t.Fatal("job plan missing after restart")
			}
			checkout := sharedCheckout{serverAssignment: expected, Path: "owner/repository", Token: strings.Repeat("x", 72)}
			if _, err := sharedCheckoutConfig(c, j, checkout); err != nil {
				t.Fatal(err)
			}
			if tc.approval {
				other := checkout
				other.PipelineApproval = "63b54f5a-1c65-4232-bee8-1fc6af8bf982"
				if _, err := sharedCheckoutConfig(c, j, other); err == nil {
					t.Fatal("another approval matched this checkout")
				}
			}
			checkout.PipelineJob = "Sibling"
			if _, err := sharedCheckoutConfig(c, j, checkout); err == nil {
				t.Fatal("another job matched this checkout")
			}
			checkout.PipelineJob = a.PipelineJob
			checkout.PipelineDigest = strings.Repeat("e", 64)
			if _, err := sharedCheckoutConfig(c, j, checkout); err == nil {
				t.Fatal("another pipeline digest matched this checkout")
			}
		})
	}
}
