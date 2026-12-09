package kubernetesexecutor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

var disposableContext = regexp.MustCompile(`^kind-sourcelab-kube-proof-[a-f0-9]{8,32}$`)

// TestDisposableCluster exercises a real, pre-provisioned kind test cluster.
// It never creates or edits operator policy or touches a default kube context.
// See KUBERNETES-EXECUTOR-VALIDATION.md for requirements beyond this smoke test.
func TestDisposableCluster(t *testing.T) {
	path := os.Getenv("SOURCELAB_PROOF_KUBECONFIG")
	if path == "" {
		t.Skip("requires opt-in, pre-provisioned disposable kind cluster")
	}
	get := func(key string) string {
		t.Helper()
		v := os.Getenv("SOURCELAB_PROOF_" + key)
		if v == "" {
			t.Fatalf("missing SOURCELAB_PROOF_%s", key)
		}
		return v
	}
	contextName := get("CONTEXT")
	if !disposableContext.MatchString(contextName) {
		t.Fatal("proof requires an explicitly named disposable kind context")
	}
	controller := os.Getenv("SOURCELAB_PROOF_CONTROLLER")
	if controller != "" && controller != "system:serviceaccount:sourcelab-proof-workload:ci-controller" {
		t.Fatal("unexpected controller identity")
	}
	run := func(ctx context.Context, input []byte, args ...string) ([]byte, error) {
		args = append([]string{"--kubeconfig", path, "--context", contextName, "--request-timeout=12s"}, args...)
		cmd := exec.CommandContext(ctx, "kubectl", args...)
		cmd.Stdin = bytes.NewReader(input)
		return cmd.CombinedOutput()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	must := func(input []byte, args ...string) []byte {
		t.Helper()
		out, err := run(ctx, input, args...)
		if err != nil {
			t.Fatalf("%s: %v: %s", args[0], err, out)
		}
		return out
	}
	server := must(nil, "config", "view", "--minify", "-o", "jsonpath={.clusters[0].cluster.server}")
	u, err := url.Parse(string(server))
	if err != nil || u.Scheme != "https" || u.User != nil || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("proof refuses non-loopback kube API")
	}
	nodeContainer := strings.TrimPrefix(contextName, "kind-") + "-worker"
	c := validConfig()
	c.Namespace = get("NAMESPACE")
	if !strings.HasPrefix(c.Namespace, "sourcelab-proof-") {
		t.Fatal("proof refuses resources outside its dedicated test namespace")
	}
	c.Image = get("IMAGE")
	c.RuntimeClass = get("RUNTIMECLASS")
	c.NodePool = get("NODE_POOL")
	positiveNamespace := get("POSITIVE_NAMESPACE")
	positivePod := get("POSITIVE_POD")
	if !dnsLabel.MatchString(positivePod) || !dnsLabel.MatchString(positiveNamespace) ||
		!strings.HasPrefix(positiveNamespace, "sourcelab-proof-") || positiveNamespace == c.Namespace {
		t.Fatal("proof requires a positive control in a separate proof namespace")
	}
	targets := []string{get("API_TARGET"), get("NODE_TARGET"), get("EXTERNAL_TARGET")}
	unique := map[string]bool{}
	for _, target := range targets {
		host, _, splitErr := net.SplitHostPort(target)
		if ip := net.ParseIP(host); splitErr != nil || ip == nil || ip.IsLoopback() || unique[target] {
			t.Fatal("positive-control network targets must be distinct non-loopback TCP IP/port pairs")
		}
		unique[target] = true
	}
	dnsTarget := get("DNS_NAME")
	if !strings.HasSuffix(dnsTarget, ".svc.cluster.local") {
		t.Fatal("proof requires deterministic cluster-local DNS")
	}

	// An unreachable listener would produce a false successful deny result.
	for _, target := range targets {
		must(nil, "exec", "-n", positiveNamespace, positivePod, "--", "/usr/local/bin/sourcelab-job-gate", "connect", target)
	}
	must(nil, "exec", "-n", positiveNamespace, positivePod, "--", "/usr/local/bin/sourcelab-job-gate", "resolve", dnsTarget)

	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	attempt := hex.EncodeToString(id)
	encoded, err := JobRequest(c, attempt)
	if err != nil {
		t.Fatal(err)
	}
	name := "sl-" + attempt
	var controllerArg []string
	if controller != "" {
		controllerArg = []string{"--as", controller}
		// A cluster administrator has RBAC, but the managed workload
		// admission still refuses this non-controller CREATE.
		if output, err := run(ctx, encoded, "create", "--dry-run=server", "-f", "-"); err == nil ||
			!bytes.Contains(output, []byte("only the dedicated controller")) {
			t.Fatalf("wrong actor admission result: %v: %s", err, output)
		}
		var requested object
		if err := json.Unmarshal(encoded, &requested); err != nil {
			t.Fatal(err)
		}
		template := objectAt(objectAt(requested, "spec"), "template")
		requestedPod, err := json.Marshal(object{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": object{"name": "direct-pod-proof", "namespace": c.Namespace,
				"annotations": objectAt(objectAt(template, "metadata"), "annotations")},
			"spec": objectAt(template, "spec"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if output, err := run(ctx, requestedPod, "create", "--dry-run=server", "-f", "-"); err == nil ||
			!bytes.Contains(output, []byte("only the dedicated controller")) {
			t.Fatalf("wrong direct Pod admission result: %v: %s", err, output)
		}
		for name, change := range map[string][2]string{
			"wrong pinned image": {c.Image, strings.Replace(c.Image, "fixture", "unapproved", 1)},
			"wrong runtime":      {c.RuntimeClass, "unapproved"},
			"runtime annotation": {"dev.gvisor.empty-dir.work.force-shared", "dev.gvisor.flag.network"},
			"service account":    {"ci-workload", "default"},
			"token projection":   {`"automountServiceAccountToken":false`, `"automountServiceAccountToken":true`},
			"unbounded volume":   {`"sizeLimit":"256Mi"`, `"sizeLimit":"512Mi"`},
			"wrong UID metadata": {`"fieldPath":"metadata.uid"`, `"fieldPath":"metadata.name"`},
		} {
			changed := bytes.Replace(encoded, []byte(change[0]), []byte(change[1]), 1)
			if bytes.Equal(changed, encoded) {
				t.Fatalf("did not mutate candidate for %s", name)
			}
			a := append([]string{"create", "--dry-run=server", "--validate=strict", "-f", "-"}, controllerArg...)
			if output, err := run(ctx, changed, a...); err == nil ||
				!bytes.Contains(output, []byte("sourcelab-proof-immutable-workloads")) {
				t.Fatalf("wrong admission result for %s: %v: %s", name, err, output)
			}
		}
	}
	must(encoded, append([]string{"create", "--dry-run=server", "--validate=strict", "-f", "-"}, controllerArg...)...)
	must(encoded, append([]string{"create", "--validate=strict", "-f", "-"}, controllerArg...)...)
	t.Cleanup(func() {
		cc, stop := context.WithTimeout(context.Background(), 25*time.Second)
		defer stop()
		out, err := run(cc, nil, append([]string{"delete", "job", name, "-n", c.Namespace, "--cascade=foreground", "--wait=true", "--ignore-not-found"}, controllerArg...)...)
		if err != nil {
			t.Errorf("foreground cleanup: %v: %s", err, out)
		}
		out, err = run(cc, nil, "get", "pods", "-n", c.Namespace, "-l", "sourcelab.dev/attempt="+attempt, "-o", "name")
		if err != nil || len(bytes.TrimSpace(out)) != 0 {
			t.Errorf("cleanup left workload pods: %v: %s", err, out)
		}
	})

	selector := "sourcelab.dev/attempt=" + attempt
	var pod string
	for pod == "" {
		out := must(nil, "get", "pods", "-n", c.Namespace, "-l", selector, "-o", "jsonpath={.items[*].metadata.name}")
		pod = string(out)
		if pod == "" {
			select {
			case <-ctx.Done():
				t.Fatal("Job never produced a Pod")
			case <-time.After(time.Second):
			}
		}
	}
	if !dnsLabel.MatchString(pod) {
		t.Fatal("unexpected Pod selection, expected exactly one Pod")
	}
	must(nil, "wait", "pod/"+pod, "-n", c.Namespace, "--for=condition=Ready", "--timeout=35s")
	var admitted map[string]any
	if err := json.Unmarshal(must(nil, "get", "pod", pod, "-n", c.Namespace, "-o", "json"), &admitted); err != nil {
		t.Fatal(err)
	}
	s := objectAt(admitted, "spec")
	if s["automountServiceAccountToken"] != false || s["runtimeClassName"] != c.RuntimeClass ||
		len(s["containers"].([]any)) != 1 || s["initContainers"] != nil || s["ephemeralContainers"] != nil ||
		len(s["volumes"].([]any)) != 3 {
		t.Fatal("unexpected admitted Pod shape")
	}
	uid := objectAt(admitted, "metadata")["uid"].(string)
	if !regexp.MustCompile(`^[a-f0-9-]{36}$`).MatchString(uid) || s["nodeName"] != nodeContainer {
		t.Fatal("unexpected workload placement or Pod UID")
	}
	// A gVisor Gofer mount reports the proxy filesystem magic in the
	// sandbox. Verify the kernel-backed volume from the trusted test node,
	// independently of the in-workload exact effective capacity/write checks.
	for file, capacity := range map[string]string{"work": "65536", "artifacts": "16384", "tmp": "4096"} {
		mount := "/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~empty-dir/" + file
		out, err := exec.CommandContext(ctx, "docker", "exec", nodeContainer, "stat", "-f", "-c", "%T %S %b", mount).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "tmpfs 4096 "+capacity {
			t.Fatalf("expected bounded node tmpfs for %s: %v: %s", file, err, out)
		}
	}
	args := []string{"exec", "-n", c.Namespace, pod, "--", "/usr/local/bin/sourcelab-job-gate", "probe", dnsTarget}
	must(nil, append(append(append([]string{}, controllerArg...), args...), targets...)...)
	must(nil, "wait", "job/"+name, "-n", c.Namespace, "--for=condition=Complete", "--timeout=20s")
	log := strings.TrimSpace(string(must(nil, "logs", "job/"+name, "-n", c.Namespace)))
	if log != "passed" {
		t.Fatal(fmt.Errorf("proof gate did not report successful completion: %q", log))
	}
}
