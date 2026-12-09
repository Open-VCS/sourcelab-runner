package kubernetesexecutor

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestDisposableStagedCluster requires the real job gate in the image and a
// short-lived, namespaced controller credential. It is deliberately separate
// from the fixture-only RuntimeClass/admission/effectiveness test.
func TestDisposableStagedCluster(t *testing.T) {
	if os.Getenv("SOURCELAB_STAGED_PROOF") == "" {
		t.Skip("requires real disposable cluster and the production gate binary")
	}
	if !disposableContext.MatchString(os.Getenv("SOURCELAB_PROOF_CONTEXT")) {
		t.Fatal("not a disposable kind context")
	}
	origin := os.Getenv("SOURCELAB_PROOF_ORIGIN")
	originURL, err := url.Parse(origin)
	if err != nil || originURL.Scheme != "https" || !net.ParseIP(originURL.Hostname()).IsLoopback() {
		t.Fatal("proof requires a loopback Kubernetes API")
	}
	read := func(name string, max int) []byte {
		t.Helper()
		path := os.Getenv(name)
		fi, err := os.Stat(path)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 || fi.Size() < 1 || fi.Size() > int64(max) {
			t.Fatalf("invalid private proof credential file: %s", name)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("unable to read private proof credential file: %s", name)
		}
		return b
	}
	c := validConfig()
	c.MilliCPU, c.MemoryMiB = 1000, 768
	c.WorkMiB, c.EphemeralMiB, c.TempMiB, c.ArtifactsMiB = 256, 128, 32, 1
	c.DeadlineSeconds, c.FinishedTTLSeconds = 120, 300
	c.Namespace = os.Getenv("SOURCELAB_PROOF_NAMESPACE")
	if c.Namespace != "sourcelab-proof-workload" {
		t.Fatal("proof refuses a namespace outside its test scope")
	}
	c.Image = os.Getenv("SOURCELAB_PROOF_IMAGE")
	c.RuntimeClass = os.Getenv("SOURCELAB_PROOF_RUNTIMECLASS")
	c.NodePool = os.Getenv("SOURCELAB_PROOF_NODE_POOL")
	ca := read("SOURCELAB_PROOF_CA_FILE", 128<<10)
	token := strings.TrimSpace(string(read("SOURCELAB_PROOF_TOKEN_FILE", 16<<10)))
	controller, err := NewController(APIConfig{Origin: origin, CAPEM: ca,
		ReadBearer: func(context.Context) (string, error) { return token, nil }}, c)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// Admission policy informers are asynchronous even when kubectl apply and
	// delete have returned. Prove positive and negative dry-runs before
	// creating any test Job; retry only this non-mutating preflight.
	ready, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	for err := controller.CheckStartup(ready, "amd64"); err != nil; err = controller.CheckStartup(ready, "amd64") {
		select {
		case <-ready.Done():
			body, _ := JobRequest(c, "59470e1f000000000000000000000000")
			command := exec.CommandContext(ctx, "kubectl", "--kubeconfig", os.Getenv("SOURCELAB_PROOF_KUBECONFIG"),
				"--context", os.Getenv("SOURCELAB_PROOF_CONTEXT"), "-n", c.Namespace,
				"--as", "system:serviceaccount:"+c.Namespace+":ci-controller", "create", "--dry-run=server", "-f", "-")
			command.Stdin = bytes.NewReader(body)
			out, _ := command.CombinedOutput()
			t.Fatalf("managed admission did not converge: %v (%s)", err, out)
		case <-time.After(250 * time.Millisecond):
		}
	}
	checkout := t.TempDir()
	if err := os.WriteFile(filepath.Join(checkout, "fixture.txt"), []byte("synthetic pinned source\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const workflow = `version: 1
steps:
  - ["/bin/sh", "-ec", "test -f fixture.txt; test ! -e /var/run/secrets/kubernetes.io/serviceaccount/token; echo kube-staged"]
`
	if err := os.WriteFile(filepath.Join(checkout, ".sourcelab-ci.yml"), []byte(workflow), 0600); err != nil {
		t.Fatal(err)
	}
	stage := func(t *testing.T) *StagedSource {
		t.Helper()
		v, err := StageSource(ctx, checkout, t.TempDir(), SourceLimits{ArchiveBytes: 1 << 20, FileBytes: 65536, Entries: 8})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := v.Close(); err != nil {
				t.Error(err)
			}
		})
		return v
	}
	assertClean := func(t *testing.T) {
		t.Helper()
		out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", os.Getenv("SOURCELAB_PROOF_KUBECONFIG"),
			"--context", os.Getenv("SOURCELAB_PROOF_CONTEXT"), "-n", c.Namespace, "get",
			"jobs,pods", "-l", "sourcelab.dev/isolated-workload=true", "-o", "name").CombinedOutput()
		if err != nil || len(strings.TrimSpace(string(out))) != 0 {
			t.Fatalf("expected no owned test workloads: %v: %s", err, out)
		}
	}

	t.Run("lease revoked before releasing staged source", func(t *testing.T) {
		var checks atomic.Int64
		v, err := controller.RunStaged(ctx, stage(t), func(context.Context) error {
			// Initial check, UID-bound receive, then UID-bound release.
			// Permit staging, but do not permit the marker-writing pipeline.
			if checks.Add(1) >= 3 {
				return fmt.Errorf("proof lease revoked")
			}
			return nil
		})
		if err == nil || checks.Load() != 3 || strings.Contains(string(v.Logs), "kube-staged") {
			t.Fatalf("revoked run did not stop at the gate (checks=%d, error=%v)", checks.Load(), err)
		}
		assertClean(t)
	})
	t.Run("fixed gate receives and runs synthetic pinned source", func(t *testing.T) {
		v, err := controller.RunStaged(ctx, stage(t), func(ctx context.Context) error { return ctx.Err() })
		if err != nil || v.ExitCode != 0 || !strings.Contains(string(v.Logs), "kube-staged\n") {
			t.Fatalf("staged execution failed: exit=%d error=%v logs=%q", v.ExitCode, err, v.Logs)
		}
		assertClean(t)
	})
}
