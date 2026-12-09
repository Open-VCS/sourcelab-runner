package runner

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeCheckoutTransportValidation(t *testing.T) {
	c, _ := fixture(t)
	dir := t.TempDir()
	c.Trigger, c.StatusToken, c.WebhookSecret, c.Branches = "server_jobs", "", "", nil
	c.RunnerToken = filepath.Join(dir, "runner-token")
	c.LoreToken = filepath.Join(dir, "lore-token")
	c.LoreBinary, c.DockerBinary, c.DockerSocket = "/opt/lore/lore", "/usr/bin/docker", "/run/user/1000/docker.sock"
	c.Image = "sha256:" + strings.Repeat("a", 64)
	c.Command = []string{"make", "test"}
	c.TimeoutSeconds, c.MemoryMiB, c.WorkMiB, c.CPUs = 120, 512, 128, 1
	for _, tc := range []struct {
		name, native, forge string
		ok                  bool
	}{
		{"TLS remote", "lores://forge.example.test/team/project", "https://forge.example.test", true},
		{"same-host IPv4", "lore://127.0.0.1:41337/team/project", "https://forge.example.test", true},
		{"same-host IPv6", "lore://[::1]:41337/team/project", "https://forge.example.test", true},
		{"cleartext forge", "lore://127.0.0.1:41337/team/project", "http://127.0.0.1:8080", false},
		{"cleartext public", "lore://203.0.113.7/team/project", "https://forge.example.test", false},
		{"cleartext private", "lore://10.0.0.4/team/project", "https://forge.example.test", false},
		{"cleartext name", "lore://localhost/team/project", "https://forge.example.test", false},
		{"cleartext missing repo", "lore://127.0.0.1:41337/", "https://forge.example.test", false},
		{"cleartext user information", "lore://user@127.0.0.1:41337/team/project", "https://forge.example.test", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := c
			config.LoreURL, config.SourceLabURL = tc.native, tc.forge
			if err := config.validate(); (err == nil) != tc.ok {
				t.Fatalf("validate = %v, want success %t", err, tc.ok)
			}
		})
	}
}

func TestPoolWorkerConfigRequiresExplicitLeaseModeAndLocalOutputs(t *testing.T) {
	c, _ := fixture(t)
	c.Trigger, c.StatusToken, c.WebhookSecret, c.Branches = "server_pool_jobs", "", "", nil
	c.RunnerToken, c.LoreToken = "/run/private/runner", "/run/private/lore"
	c.LoreBinary, c.DockerBinary, c.DockerSocket = "/opt/lore/lore", "/usr/bin/docker", "/run/user/1000/docker.sock"
	c.Image = "sha256:" + strings.Repeat("a", 64)
	c.RepositoryPipeline = true
	c.TimeoutSeconds, c.MemoryMiB, c.WorkMiB, c.CPUs = 120, 512, 128, 1
	c.ArtifactMiB, c.RetainedMiB = 16, 128
	if err := c.validate(); err != nil || !c.serverJobs() || !c.poolJobs() {
		t.Fatalf("valid opt-in with local artifacts rejected: %v", err)
	}
	for _, edit := range []func(*Config){
		func(c *Config) { c.StatusToken = "/run/private/status" },
		func(c *Config) { c.WebhookSecret = "/run/private/webhook" },
		func(c *Config) { c.Branches = []string{strings.Repeat("b", 32)} },
		func(c *Config) { c.RepositoryPipeline = false },
		func(c *Config) { c.Command = []string{"make", "test"} },
		func(c *Config) { c.RepositoryPipeline, c.Command = false, []string{"make", "test"} },
		func(c *Config) { c.LoreURL = "lore://forge.example.test/team/project" },
		func(c *Config) { c.Image = "latest" },
		func(c *Config) { c.PublishLogs = true },
		func(c *Config) { c.PublishArtifacts = true },
	} {
		invalid := c
		edit(&invalid)
		if err := invalid.validate(); err == nil {
			t.Fatal("invalid pooled configuration accepted")
		}
	}
	legacy := c
	legacy.Trigger, legacy.Command, legacy.RepositoryPipeline = "server_jobs", []string{"make", "test"}, false
	if err := legacy.validate(); err != nil {
		t.Fatalf("legacy fixed-command worker must remain supported: %v", err)
	}
}
