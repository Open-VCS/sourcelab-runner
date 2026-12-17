package runner

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsLoreCredentialEnvironmentIsSeparate(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"LORE_AUTH_PATH", "LORE_GLOBAL_PATH", "LORE_AUTH_STORE", "SSL_CERT_FILE", "LORE_TOKEN", "LORE_IDENTITY_TOKEN"} {
		t.Setenv(name, "not-inherited-from-parent")
	}
	asMap := func(entries []string) map[string]string {
		m := make(map[string]string)
		for _, entry := range entries {
			k, v, ok := strings.Cut(entry, "=")
			if !ok || m[k] != "" {
				t.Fatalf("invalid or duplicate environment field %s", k)
			}
			m[k] = v
		}
		return m
	}
	ca := filepath.Join(home, "tls.pem")
	lore := asMap(loreEnvironment(home, ca))
	expected := map[string]string{"LORE_AUTH_PATH": filepath.Join(home, "lore-auth"), "LORE_GLOBAL_PATH": filepath.Join(home, "lore-global"), "LORE_AUTH_STORE": "fallback", "SSL_CERT_FILE": ca}
	for k, v := range expected {
		if lore[k] != v {
			t.Errorf("Lore environment did not set %s to its explicit value", k)
		}
	}
	if _, ok := lore["LORE_TOKEN"]; ok {
		t.Fatal("ambient credential entered the isolated Lore environment")
	}
	work := t.TempDir()
	jobEnv, err := windowsWorkloadEnvironment(work)
	if err != nil {
		t.Fatal(err)
	}
	job := asMap(jobEnv)
	if job["TEMP"] != work || job["USERPROFILE"] != work {
		t.Fatal("job environment not scoped to workload workspace")
	}
	for name := range job {
		if strings.HasPrefix(name, "LORE_") || name == "SSL_CERT_FILE" {
			t.Errorf("job inherited supervisor-only field %s", name)
		}
	}
}
