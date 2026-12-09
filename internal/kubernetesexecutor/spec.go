// Package kubernetesexecutor constructs an isolated Job request. It does not
// register a runner capability or contact a Kubernetes API.
package kubernetesexecutor

import (
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
)

const workloadLabel = "sourcelab.dev/isolated-workload"
const nodePoolLabel = "sourcelab.dev.node-restriction.kubernetes.io/runner-pool"

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var digestImage = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(:[1-9][0-9]{0,4})?/[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*@sha256:[a-f0-9]{64}$`)
var attemptID = regexp.MustCompile(`^[a-f0-9]{32}$`)

// Config is operator-supplied. No pipeline-controlled fields belong here.
type Config struct {
	Namespace, ServiceAccount, RuntimeClass, NodePool, Image string
	MilliCPU, MemoryMiB, EphemeralMiB                        int
	WorkMiB, ArtifactsMiB, TempMiB                           int
	DeadlineSeconds, FinishedTTLSeconds                      int
}

type object map[string]any

func (c Config) validate() error {
	if !dnsLabel.MatchString(c.Namespace) || c.Namespace == "default" || c.Namespace == "kube-system" ||
		c.Namespace == "kube-public" || c.Namespace == "kube-node-lease" ||
		!dnsLabel.MatchString(c.ServiceAccount) || c.ServiceAccount == "default" ||
		!dnsLabel.MatchString(c.RuntimeClass) || !dnsLabel.MatchString(c.NodePool) {
		return errors.New("dedicated namespace, workload service account, RuntimeClass, and restricted node pool are required")
	}
	if len(c.Image) > 512 || !digestImage.MatchString(c.Image) {
		return errors.New("workload image must be an operator-approved, registry-qualified SHA-256 digest")
	}
	if !between(c.MilliCPU, 100, 64000) || !between(c.MemoryMiB, 256, 131072) ||
		!between(c.EphemeralMiB, 32, 16384) || !between(c.WorkMiB, 1, 65536) ||
		!between(c.ArtifactsMiB, 1, 32768) || !between(c.TempMiB, 1, 8192) ||
		c.WorkMiB+c.ArtifactsMiB+c.TempMiB+128 > c.MemoryMiB ||
		!between(c.DeadlineSeconds, 30, 3600) || !between(c.FinishedTTLSeconds, 60, 3600) {
		return errors.New("limits must be positive, bounded, and leave at least 128 MiB beyond all memory-backed volumes")
	}
	return nil
}

func between(v, min, max int) bool { return v >= min && v <= max }
func mebibytes(v int) string       { return strconv.Itoa(v) + "Mi" }

// JobRequest produces a fixed sandbox spec. The supplied attempt must be a
// random 128-bit identifier owned by the controller, not a user or job name.
// Restricted admission, node PID limits, and actual network isolation are
// external prerequisites, not properties this JSON can establish.
func JobRequest(c Config, attempt string) ([]byte, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	if !attemptID.MatchString(attempt) {
		return nil, errors.New("invalid controller attempt ID")
	}
	labels := object{workloadLabel: "true", "sourcelab.dev/attempt": attempt}
	limits := object{
		"cpu":               strconv.Itoa(c.MilliCPU) + "m",
		"memory":            mebibytes(c.MemoryMiB),
		"ephemeral-storage": mebibytes(c.EphemeralMiB),
	}
	var mounts, volumes []object
	annotations := object{}
	for _, v := range []struct {
		name, path string
		limit      int
	}{{"work", "/work", c.WorkMiB}, {"artifacts", "/artifacts", c.ArtifactsMiB}, {"tmp", "/tmp", c.TempMiB}} {
		annotations["dev.gvisor.empty-dir."+v.name+".force-shared"] = "true"
		mounts = append(mounts, object{"name": v.name, "mountPath": v.path})
		volumes = append(volumes, object{"name": v.name, "emptyDir": object{"medium": "Memory", "sizeLimit": mebibytes(v.limit)}})
	}
	return json.Marshal(object{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": object{"name": "sl-" + attempt, "namespace": c.Namespace, "labels": labels},
		"spec": object{
			"backoffLimit": 0, "completions": 1, "parallelism": 1,
			"podReplacementPolicy":    "Failed",
			"activeDeadlineSeconds":   c.DeadlineSeconds,
			"ttlSecondsAfterFinished": c.FinishedTTLSeconds,
			"template": object{
				"metadata": object{"labels": labels, "annotations": annotations},
				"spec": object{
					"restartPolicy": "Never", "runtimeClassName": c.RuntimeClass,
					"automountServiceAccountToken": false, "serviceAccountName": c.ServiceAccount,
					"enableServiceLinks": false, "hostNetwork": false, "hostPID": false, "hostIPC": false,
					"shareProcessNamespace": false, "terminationGracePeriodSeconds": 10,
					"os":           object{"name": "linux"},
					"nodeSelector": object{"kubernetes.io/os": "linux", "kubernetes.io/arch": "amd64", nodePoolLabel: c.NodePool},
					"securityContext": object{
						"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532,
						"supplementalGroupsPolicy": "Strict",
						"seccompProfile":           object{"type": "RuntimeDefault"},
					},
					"containers": []object{{
						"name": "workload", "image": c.Image, "imagePullPolicy": "Never",
						"command":    []string{"/usr/local/bin/sourcelab-job-gate"},
						"args":       []string{"--wait-for-staged-input"},
						"workingDir": "/work",
						"env":        []object{{"name": "SOURCELAB_POD_UID", "valueFrom": object{"fieldRef": object{"fieldPath": "metadata.uid"}}}},
						"resources":  object{"requests": limits, "limits": limits},
						"securityContext": object{
							"privileged": false, "allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
							"capabilities": object{"drop": []string{"ALL"}},
						},
						"volumeMounts": mounts,
					}},
					"volumes": volumes,
				},
			},
		},
	})
}

// DenyNetworkPolicyRequest is the baseline for a dedicated namespace with no
// other allow policies. Installing it does not demonstrate CNI, node/metadata,
// or cluster egress isolation. Runner credentials must not be allowed to edit it.
func DenyNetworkPolicyRequest(c Config) ([]byte, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	return json.Marshal(object{
		"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
		"metadata": object{"namespace": c.Namespace, "name": "sourcelab-default-deny"},
		"spec": object{
			"podSelector": object{}, "policyTypes": []string{"Ingress", "Egress"},
			"ingress": []object{}, "egress": []object{},
		},
	})
}
