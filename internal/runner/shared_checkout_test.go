package runner

import (
	"context"
	"encoding/json"
	"errors"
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
	for _, edit := range []func(*Config){
		func(c *Config) { c.LoreToken = "/etc/reusable" },
		func(c *Config) { c.RepositoryID = repository },
		func(c *Config) { c.LoreRepositoryID = strings.Repeat("a", 32) },
		func(c *Config) { c.LoreURL += "/some/repo" },
		func(c *Config) { c.LoreAuthURL = "http://127.0.0.1:8080" },
		func(c *Config) { c.CheckoutCredentialDirectory = "" },
		func(c *Config) { c.CheckoutCredentialDirectory = "/run/example/../credentials" },
		func(c *Config) { c.PublishLogs = true },
		func(c *Config) { c.Command = []string{"operator", "command"} },
	} {
		wrong := c
		edit(&wrong)
		if err := wrong.validate(); err == nil {
			t.Fatal("accepted invalid shared configuration")
		}
	}
}
