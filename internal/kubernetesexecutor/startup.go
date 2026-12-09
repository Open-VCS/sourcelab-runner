package kubernetesexecutor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
)

// CheckStartup submits only a dry-run Job and fails closed if the API does
// not admit the configured exact target. It proves API/credential/admission
// reachability, not that an arbitrary cluster enforces the full security policy.
func (c *Controller) CheckStartup(ctx context.Context, arch string) error {
	if arch != "amd64" {
		return errors.New("Kubernetes workload architecture not proven")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return errors.New("cannot allocate Kubernetes startup probe")
	}
	attempt := hex.EncodeToString(nonce[:])
	body, err := JobRequest(c.spec, attempt)
	if err != nil {
		return err
	}
	type spec struct {
		Spec struct {
			Template struct {
				Spec struct {
					NodeSelector       map[string]string
					RuntimeClassName   string
					ServiceAccountName string
					Containers         []struct{ Name, Image string }
				}
			}
		}
	}
	valid := func(admitted spec) bool {
		p := admitted.Spec.Template.Spec
		return p.NodeSelector["kubernetes.io/os"] == "linux" && p.NodeSelector["kubernetes.io/arch"] == arch &&
			p.NodeSelector[nodePoolLabel] == c.spec.NodePool && p.RuntimeClassName == c.spec.RuntimeClass &&
			p.ServiceAccountName == c.spec.ServiceAccount && len(p.Containers) == 1 && p.Containers[0].Name == "workload" &&
			p.Containers[0].Image == c.spec.Image
	}
	var generated spec
	if json.Unmarshal(body, &generated) != nil || !valid(generated) {
		return errors.New("Kubernetes startup workload does not pin the required architecture and sandbox")
	}
	data, err := c.request(ctx, http.MethodPost, c.jobs()+"?dryRun=All", body, maxAPIResponse)
	if err != nil {
		return errors.New("Kubernetes API did not admit the configured sandbox dry-run Job")
	}
	var job kubeJob
	var admitted spec
	if json.Unmarshal(data, &job) != nil || !c.verifiesJob(job, "sl-"+attempt, attempt, "") ||
		json.Unmarshal(data, &admitted) != nil || !valid(admitted) {
		return errors.New("Kubernetes API returned a different workload identity or sandbox")
	}
	// Removing the pinned runtime is valid basic Kubernetes schema, but must
	// be rejected by the dedicated workload admission policy. Dry-run means
	// neither this control nor the positive probe creates a runnable object.
	var unsafe object
	if json.Unmarshal(body, &unsafe) != nil {
		return errors.New("cannot construct Kubernetes admission probe")
	}
	template := unsafe["spec"].(map[string]any)["template"].(map[string]any)
	delete(template["spec"].(map[string]any), "runtimeClassName")
	denial, err := json.Marshal(unsafe)
	if err != nil {
		return errors.New("cannot encode Kubernetes admission probe")
	}
	_, err = c.request(ctx, http.MethodPost, c.jobs()+"?dryRun=All", denial, maxAPIResponse)
	var status apiStatusError
	if !errors.As(err, &status) || (status.status != http.StatusForbidden && status.status != http.StatusUnprocessableEntity) {
		return errors.New("Kubernetes API did not deny an unpinned-runtime dry-run workload")
	}
	return nil
}
