package kubernetesexecutor

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestStartupRequiresAdmittedPinnedWorkloadAndRejectsUnsafeRuntime(t *testing.T) {
	for _, mode := range []string{"valid", "denied", "changed selector", "no custom admission"} {
		t.Run(mode, func(t *testing.T) {
			requests := 0
			c, _ := controllerFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Method != "POST" || r.URL.Query().Get("dryRun") != "All" || r.URL.Path != "/apis/batch/v1/namespaces/"+validConfig().Namespace+"/jobs" {
					t.Fatal("startup attempted a non-dry-run call")
				}
				var job object
				if err := json.NewDecoder(r.Body).Decode(&job); err != nil {
					t.Error("invalid dry-run body")
					w.WriteHeader(400)
					return
				}
				metadata := job["metadata"].(map[string]any)
				metadata["uid"] = "test-dry-run-uid"
				spec := job["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
				selectors := spec["nodeSelector"].(map[string]any)
				if mode == "denied" {
					w.WriteHeader(403)
					return
				}
				if mode == "changed selector" {
					selectors["kubernetes.io/arch"] = "arm64"
				}
				if _, hasRuntime := spec["runtimeClassName"]; !hasRuntime && mode != "no custom admission" {
					w.WriteHeader(403)
					return
				}
				_ = json.NewEncoder(w).Encode(job)
			}))
			err := c.CheckStartup(t.Context(), "amd64")
			if (err == nil) != (mode == "valid") {
				t.Fatalf("probe=%v", err)
			}
			if (mode == "valid" || mode == "no custom admission") && requests != 2 {
				t.Fatalf("expected positive and negative dry-runs; got %d", requests)
			}
		})
	}
}
