//go:build linux

package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func kubeConfigFixture(root string) Config {
	return Config{Executor: "kubernetes", Trigger: sharedJobsTrigger, RepositoryPipeline: true, SourceLabURL: "https://forge.invalid",
		LoreURL: "lores://native.invalid", StateDirectory: root, CheckoutCredentialDirectory: root + "/private",
		RunnerToken: root + "/runner-token", LoreBinary: "/opt/stock/lore", Image: "registry.invalid/acme/worker@sha256:" + strings.Repeat("a", 64),
		TimeoutSeconds: 120, MemoryMiB: 768, WorkMiB: 256, CPUs: 1,
		Kubernetes: &KubernetesConfig{APIOrigin: "https://cluster.invalid", CAFile: root + "/ca", TokenFile: root + "/token",
			Namespace: "workers", ServiceAccount: "workload", RuntimeClass: "isolated", NodePool: "runner", EphemeralMiB: 128, TempMiB: 32,
			SourceArchiveMiB: 128, SourceFileMiB: 64, SourceEntries: 1024}}
}

func TestKubernetesConfigAndClaimFailClosed(t *testing.T) {
	for _, key := range []string{"valid", "wrong trigger", "ambient Docker", "TLS missing", "wrong runtime", "oversized", "artifact output", "wrong image"} {
		t.Run(key, func(t *testing.T) {
			c := kubeConfigFixture(t.TempDir())
			switch key {
			case "wrong trigger":
				c.Trigger = serverPoolJobsTrigger
			case "ambient Docker":
				c.DockerSocket = "/var/run/docker.sock"
			case "TLS missing":
				c.Kubernetes.CAFile = ""
			case "wrong runtime":
				c.Kubernetes.RuntimeClass = ""
			case "oversized":
				c.Kubernetes.SourceFileMiB = c.WorkMiB
			case "artifact output":
				c.ArtifactMiB = 1
			case "wrong image":
				c.Image = "sha256:" + strings.Repeat("f", 64)
			}
			if err := c.validate(); (err == nil) != (key == "valid") {
				t.Fatalf("config validation: %v", err)
			}
		})
	}
	root := t.TempDir()
	c := kubeConfigFixture(root)
	if err := os.WriteFile(c.RunnerToken, []byte(sharedRunnerTokenPrefix+strings.Repeat("x", 48)), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var f map[string]string
		if err := json.NewDecoder(r.Body).Decode(&f); err != nil || f["action"] != "claim" || f["executor"] != "kubernetes" ||
			f["os"] != "linux" || f["arch"] != "amd64" {
			t.Error("unexpected executor claim")
		}
		w.WriteHeader(204)
	}))
	defer forge.Close()
	c.SourceLabURL = forge.URL
	s := &service{c: c, client: forge.Client()}
	if err := s.claim(t.Context()); err == nil || calls != 0 {
		t.Fatal("claimed without proved startup")
	}
	s.kubernetes = &kubernetesBackend{ready: true}
	if err := s.claim(t.Context()); err != errNoServerJob || calls != 1 {
		t.Fatalf("claim err=%v calls=%d", err, calls)
	}
}

func TestKubernetesCredentialFilesRejectSymlinksPublicAndSharedLinks(t *testing.T) {
	d := t.TempDir()
	file := filepath.Join(d, "token")
	if err := os.WriteFile(file, []byte(strings.Repeat("x", 48)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readKubeCredential(file, 8194); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(d, "redirect")
	if err := os.Symlink(file, symlink); err != nil {
		t.Fatal(err)
	}
	if _, err := readKubeCredential(symlink, 8194); err == nil {
		t.Fatal("accepted symlink")
	}
	if err := os.Chmod(file, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := readKubeCredential(file, 8194); err == nil {
		t.Fatal("accepted public credential")
	}
	if err := os.Chmod(file, 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(file, filepath.Join(d, "another-name")); err != nil {
		t.Fatal(err)
	}
	if _, err := readKubeCredential(file, 8194); err == nil {
		t.Fatal("accepted hard link")
	}
}
