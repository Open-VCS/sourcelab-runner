package kubernetesexecutor

import (
	"encoding/json"
	"strings"
	"testing"
)

const attempt = "0123456789abcdef0123456789abcdef"

func validConfig() Config {
	return Config{
		Namespace: "ci-isolated", ServiceAccount: "ci-workload", RuntimeClass: "isolated",
		NodePool: "isolated",
		Image:    "registry.example.com/ci/workload@sha256:" + strings.Repeat("f", 64),
		MilliCPU: 500, MemoryMiB: 1024, EphemeralMiB: 128,
		WorkMiB: 256, ArtifactsMiB: 64, TempMiB: 16,
		DeadlineSeconds: 90, FinishedTTLSeconds: 60,
	}
}

func decode(t *testing.T, raw []byte, err error) map[string]any {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var req map[string]any
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func objectAt(m map[string]any, key string) map[string]any { return m[key].(map[string]any) }

func TestJobRequestRequiresValidOperatorConfiguration(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"default namespace":       func(c *Config) { c.Namespace = "default" },
		"system namespace":        func(c *Config) { c.Namespace = "kube-system" },
		"path namespace":          func(c *Config) { c.Namespace = "ci/isolated" },
		"default service account": func(c *Config) { c.ServiceAccount = "default" },
		"missing runtime class":   func(c *Config) { c.RuntimeClass = "" },
		"missing node pool":       func(c *Config) { c.NodePool = "" },
		"mutable image":           func(c *Config) { c.Image = "registry.example.com/ci/workload:latest" },
		"empty image digest":      func(c *Config) { c.Image = "registry.example.com/ci/workload@sha256:" },
		"missing CPU":             func(c *Config) { c.MilliCPU = 0 },
		"zero-sized work":         func(c *Config) { c.WorkMiB = 0 },
		"exceeds memory budget":   func(c *Config) { c.WorkMiB = c.MemoryMiB - c.ArtifactsMiB - c.TempMiB },
		"unbounded deadline":      func(c *Config) { c.DeadlineSeconds = 1 << 25 },
		"missing expiry":          func(c *Config) { c.FinishedTTLSeconds = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			c := validConfig()
			mutate(&c)
			if _, err := JobRequest(c, attempt); err == nil {
				t.Fatal("invalid config produced a job")
			}
			if _, err := DenyNetworkPolicyRequest(c); err == nil {
				t.Fatal("invalid config produced a policy")
			}
		})
	}
	if _, err := JobRequest(validConfig(), "injected/path"); err == nil {
		t.Fatal("invalid attempt accepted")
	}
}

func TestJobRequestRestrictedShape(t *testing.T) {
	raw, err := JobRequest(validConfig(), attempt)
	req := decode(t, raw, err)
	metadata := objectAt(req, "metadata")
	if req["kind"] != "Job" || metadata["name"] != "sl-"+attempt || metadata["namespace"] != "ci-isolated" {
		t.Fatal("unexpected job identity")
	}
	job := objectAt(req, "spec")
	if job["backoffLimit"] != float64(0) || job["parallelism"] != float64(1) ||
		job["completions"] != float64(1) || job["podReplacementPolicy"] != "Failed" ||
		job["activeDeadlineSeconds"] != float64(90) || job["ttlSecondsAfterFinished"] != float64(60) {
		t.Fatal("unsafe Job defaults")
	}
	pod := objectAt(objectAt(job, "template"), "spec")
	for _, k := range []string{"automountServiceAccountToken", "hostNetwork", "hostPID", "hostIPC", "shareProcessNamespace", "enableServiceLinks"} {
		if pod[k] != false {
			t.Fatalf("%s not disabled", k)
		}
	}
	for _, k := range []string{"initContainers", "ephemeralContainers", "imagePullSecrets", "nodeName", "tolerations"} {
		if _, present := pod[k]; present {
			t.Fatalf("%s unexpectedly set", k)
		}
	}
	podSec := objectAt(pod, "securityContext")
	if pod["restartPolicy"] != "Never" || pod["runtimeClassName"] != "isolated" ||
		objectAt(pod, "nodeSelector")[nodePoolLabel] != "isolated" ||
		pod["serviceAccountName"] != "ci-workload" || podSec["runAsNonRoot"] != true ||
		podSec["runAsUser"] != float64(65532) || podSec["supplementalGroupsPolicy"] != "Strict" ||
		objectAt(podSec, "seccompProfile")["type"] != "RuntimeDefault" {
		t.Fatal("unsafe Pod defaults")
	}
	containers := pod["containers"].([]any)
	if len(containers) != 1 {
		t.Fatal("expected exactly one workload container")
	}
	container := containers[0].(map[string]any)
	sec := objectAt(container, "securityContext")
	if container["image"] != validConfig().Image || container["imagePullPolicy"] != "Never" ||
		sec["readOnlyRootFilesystem"] != true || sec["privileged"] != false ||
		sec["allowPrivilegeEscalation"] != false || objectAt(sec, "capabilities")["drop"].([]any)[0] != "ALL" {
		t.Fatal("unsafe container defaults")
	}
	env := container["env"].([]any)
	if len(env) != 1 || container["envFrom"] != nil {
		t.Fatal("container can receive ambient credentials")
	}
	if e := env[0].(map[string]any); e["name"] != "SOURCELAB_POD_UID" || objectAt(objectAt(e, "valueFrom"), "fieldRef")["fieldPath"] != "metadata.uid" {
		t.Fatal("container missing authenticated workload identity")
	}
	res := objectAt(container, "resources")
	for _, k := range []string{"limits", "requests"} {
		r := objectAt(res, k)
		if r["cpu"] != "500m" || r["memory"] != "1024Mi" || r["ephemeral-storage"] != "128Mi" {
			t.Fatalf("incorrect resource %s: %v", k, r)
		}
	}
	sizes := map[string]string{"work": "256Mi", "artifacts": "64Mi", "tmp": "16Mi"}
	volumes := pod["volumes"].([]any)
	if len(volumes) != len(sizes) {
		t.Fatal("wrong number of bounded mounts")
	}
	for _, value := range volumes {
		v := value.(map[string]any)
		e := objectAt(v, "emptyDir")
		if len(v) != 2 || e["medium"] != "Memory" || e["sizeLimit"] != sizes[v["name"].(string)] {
			t.Fatalf("unsafe volume: %v", v)
		}
	}
}

func TestDenyNetworkPolicyRequestCoversNamespaceInBothDirections(t *testing.T) {
	raw, err := DenyNetworkPolicyRequest(validConfig())
	req := decode(t, raw, err)
	if req["kind"] != "NetworkPolicy" || objectAt(req, "metadata")["namespace"] != "ci-isolated" {
		t.Fatal("wrong policy target")
	}
	spec := objectAt(req, "spec")
	if len(objectAt(spec, "podSelector")) != 0 || len(spec["egress"].([]any)) != 0 ||
		len(spec["ingress"].([]any)) != 0 ||
		strings.Join([]string{spec["policyTypes"].([]any)[0].(string), spec["policyTypes"].([]any)[1].(string)}, ",") != "Ingress,Egress" {
		t.Fatal("policy does not deny all ingress and egress")
	}
}
