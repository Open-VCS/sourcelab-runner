//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Open-VCS/sourcelab-runner/internal/runner"
)

func TestPrepareSetupCreatesPrivateDefaultsAndPreservesFiles(t *testing.T) {
	etc := t.TempDir()
	uid, gid := os.Geteuid(), os.Getegid()
	if err := prepareSetup(etc, uid, gid); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(etc, setupDir, "runner.toml")
	assertSetupMode(t, filepath.Join(etc, setupDir), 0o700)
	assertSetupMode(t, config, 0o600)
	for _, name := range []string{"runner-token", "lore-token"} {
		p := filepath.Join(etc, setupDir, name)
		assertSetupMode(t, p, 0o600)
		if b, err := os.ReadFile(p); err != nil || len(b) != 0 {
			t.Fatalf("new %s was not empty: %v", name, err)
		}
	}
	cfg, err := runner.LoadConfig(config)
	if err != nil || cfg.StateDirectory != "/var/lib/sourcelab-runner/state" {
		t.Fatalf("invalid packaged default: %v", err)
	}
	existing := map[string]string{
		config: "operator TOML\n",
		filepath.Join(etc, setupDir, "runner-token"): "operator runner secret\n",
		filepath.Join(etc, setupDir, "lore-token"):   "operator Lore secret\n",
	}
	for p, contents := range existing {
		if err := os.WriteFile(p, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := prepareSetup(etc, uid, gid); err != nil {
		t.Fatal(err)
	}
	for p, contents := range existing {
		if b, err := os.ReadFile(p); err != nil || string(b) != contents {
			t.Fatalf("operator file %s changed: %v", filepath.Base(p), err)
		}
	}
}

func TestPrepareSetupRefusesUnsafeExistingPaths(t *testing.T) {
	uid, gid := os.Geteuid(), os.Getegid()
	for _, tc := range []struct {
		name string
		make func(t *testing.T, etc, target string)
	}{
		{"directory symlink", func(t *testing.T, etc, target string) {
			if err := os.Symlink(filepath.Dir(target), filepath.Join(etc, setupDir)); err != nil {
				t.Fatal(err)
			}
		}},
		{"file symlink", func(t *testing.T, etc, target string) {
			dir := filepath.Join(etc, setupDir)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, "runner.toml")); err != nil {
				t.Fatal(err)
			}
		}},
		{"hard-linked config", func(t *testing.T, etc, target string) {
			dir := filepath.Join(etc, setupDir)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(target, filepath.Join(dir, "runner.toml")); err != nil {
				t.Fatal(err)
			}
		}},
		{"writable config directory", func(t *testing.T, etc, target string) {
			dir := filepath.Join(etc, setupDir)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o770); err != nil {
				t.Fatal(err)
			}
		}},
		{"writable setup parent", func(t *testing.T, etc, target string) {
			if err := os.Chmod(etc, 0o770); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			etc := t.TempDir()
			target := filepath.Join(t.TempDir(), "unchanged")
			if err := os.WriteFile(target, []byte("operator data"), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.make(t, etc, target)
			if err := prepareSetup(etc, uid, gid); err == nil {
				t.Fatal("setup accepted an unsafe path")
			}
			if b, err := os.ReadFile(target); err != nil || string(b) != "operator data" {
				t.Fatalf("target changed: %v", err)
			}
			assertSetupMode(t, target, 0o600)
		})
	}
}

func TestSetupRejectsExtraArguments(t *testing.T) {
	if err := runSetup([]string{"unexpected"}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("extra arguments: %v", err)
	}
}

func assertSetupMode(t *testing.T, path string, expected os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != expected {
		t.Fatalf("%s mode %04o, want %04o", path, info.Mode().Perm(), expected)
	}
}

func TestServiceConfigUsesOnlyScopedTokenCopies(t *testing.T) {
	dir := t.TempDir()
	data := strings.Replace(setupExample, `# ca_file = "/etc/sourcelab-runner/forge-ca.pem"`, `ca_file = "/etc/sourcelab-runner/forge-ca.pem"`, 1)
	if err := os.WriteFile(filepath.Join(dir, "runner.toml"), []byte(data), 0o400); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadServiceConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RunnerToken != filepath.Join(dir, "runner-token") || cfg.LoreToken != filepath.Join(dir, "lore-token") || cfg.CAFile != filepath.Join(dir, "forge-ca.pem") {
		t.Fatal("service config did not select service-scoped credentials")
	}
	for _, missing := range []string{"", "relative"} {
		if _, err := loadServiceConfig(missing); err == nil {
			t.Fatal("accepted an invalid systemd credential directory")
		}
	}
}

func TestSharedSetupOnlyCreatesRootManagedSharedFiles(t *testing.T) {
	etc := t.TempDir()
	if err := prepareSetupMode(etc, os.Geteuid(), os.Getegid(), true); err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(etc, setupDir)
	assertSetupMode(t, d, 0700)
	for _, name := range []string{"shared.toml", "shared-runner-token"} {
		assertSetupMode(t, filepath.Join(d, name), 0600)
	}
	for _, name := range []string{"runner.toml", "runner-token", "lore-token"} {
		if _, err := os.Stat(filepath.Join(d, name)); !os.IsNotExist(err) {
			t.Fatalf("shared setup touched %s", name)
		}
	}
	token := filepath.Join(d, "shared-runner-token")
	if err := os.WriteFile(token, []byte("operator token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepareSetupMode(etc, os.Geteuid(), os.Getegid(), true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(token); err != nil || string(got) != "operator token" {
		t.Fatal("setup replaced existing shared runner token")
	}
}

func TestSharedServiceConfigDoesNotLoadStaticLoreToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runner.toml")
	if err := os.WriteFile(path, []byte(sharedSetupExample), 0400); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadServiceConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LoreToken != "" || cfg.RunnerToken != filepath.Join(dir, "runner-token") ||
		cfg.CheckoutCredentialDirectory != "/run/sourcelab-runner-checkout/private" {
		t.Fatal("shared service did not enforce its own narrow credential scope")
	}
	wrong := strings.ReplaceAll(sharedSetupExample, "/run/sourcelab-runner-checkout/private", "/some/other/mount")
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(wrong), 0400); err != nil {
		t.Fatal(err)
	}
	if _, err := loadServiceConfig(dir); err == nil {
		t.Fatal("shared service accepted unrelated credential workspace")
	}
}

func TestKubernetesSetupPrivatelyProvisionsSeparateCredentials(t *testing.T) {
	parent := t.TempDir()
	if err := prepareSetupFiles(parent, os.Geteuid(), os.Getegid(), false, true); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(parent, setupDir)
	for _, name := range []string{"kubernetes.toml", "kubernetes-runner-token", "kubernetes-controller-token", "kubernetes-ca.pem"} {
		st, err := os.Stat(filepath.Join(config, name))
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatalf("%s did not receive private permissions: %v", name, err)
		}
	}
	p := filepath.Join(config, "kubernetes-runner-token")
	if err := os.WriteFile(p, []byte("operator value"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepareSetupFiles(parent, os.Geteuid(), os.Getegid(), false, true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p)
	if err != nil || string(data) != "operator value" {
		t.Fatal("setup did not preserve existing credentials")
	}
}
