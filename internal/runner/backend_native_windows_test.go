package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestWindowsNativeCheckoutTransfer(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "artifact.bin"), []byte("a\x00b"), 0600); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := copyWindowsCheckout(t.Context(), src, dst, 3); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "artifact.bin")); err != nil || string(data) != "a\x00b" {
		t.Fatalf("copied bytes %q: %v", data, err)
	}
	if err := copyWindowsCheckout(t.Context(), src, t.TempDir(), 2); err == nil {
		t.Fatal("excessive checkout was accepted")
	}
	if err := os.Mkdir(filepath.Join(src, ".lore"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := copyWindowsCheckout(t.Context(), src, t.TempDir(), 100); err == nil {
		t.Fatal("native metadata was copied")
	}
}

func TestWindowsNativeRejectsUnsupportedModesBeforeStartup(t *testing.T) {
	dir := t.TempDir()
	c := Config{Executor: "windows-native", Trigger: serverJobsTrigger, StateDirectory: filepath.Join(dir, "state"),
		Windows: &WindowsNativeConfig{WorkerAccount: "local-worker", WorkerPasswordFile: filepath.Join(dir, "private", "worker"),
			WorkDirectory: filepath.Join(dir, "work"), CheckoutMiB: 64},
		LoreBinary: filepath.Join(dir, "lore.exe"), LoreURL: "lores://fixture.example/repo", SourceLabURL: "https://fixture.example",
		LoreToken: filepath.Join(dir, "private", "lore"), RunnerToken: filepath.Join(dir, "private", "runner"), RepositoryID: uuid.NewString(), LoreRepositoryID: strings.Repeat("a", 32),
		Command: []string{filepath.Join(dir, "tools", "operator.exe")}, TimeoutSeconds: 15, MemoryMiB: 512, CPUs: 1}
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"shared":                func(c *Config) { c.Trigger = sharedJobsTrigger },
		"pool":                  func(c *Config) { c.Trigger = serverPoolJobsTrigger },
		"repository-controlled": func(c *Config) { c.RepositoryPipeline = true },
		"disk quota claim":      func(c *Config) { c.WorkMiB = 1024 },
		"docker":                func(c *Config) { c.DockerSocket = filepath.Join(dir, "socket") },
		"unbounded checkout":    func(c *Config) { w := *c.Windows; w.CheckoutMiB = 0; c.Windows = &w },
	} {
		t.Run(name, func(t *testing.T) {
			f := c
			change(&f)
			if f.validate() == nil {
				t.Fatal("unsupported configuration accepted")
			}
		})
	}
	mapped := c
	mapped.RepositoryPipeline = true
	mapped.Command = nil
	w := *c.Windows
	mapped.Windows = &w
	mapped.Windows.Actions = map[string][]string{"build": c.Command}
	if err := mapped.validate(); err != nil {
		t.Fatal("valid Windows action rejected", err)
	}
	if mapped.queueScopeSuffix() == c.queueScopeSuffix() {
		t.Fatal("legacy and negotiated jobs share a queue")
	}
	for desc, argv := range map[string][]string{"no arguments": nil, "in workspace": {filepath.Join(w.WorkDirectory, "build.exe")}, "not exe": {filepath.Join(dir, "build.cmd")}, "relative": {"build.exe"}} {
		mapped.Windows.Actions["build"] = argv
		if mapped.validate() == nil {
			t.Fatalf("accepted %s", desc)
		}
	}
	ready := false
	if err := ServeWithReady(t.Context(), c, nil, func() { ready = true }); err == nil || ready {
		t.Fatal("missing Windows credentials allowed startup")
	}
}
