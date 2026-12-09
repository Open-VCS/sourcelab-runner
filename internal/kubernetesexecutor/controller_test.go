package kubernetesexecutor

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testToken = "unit-test-controller-token-5917"

func controllerFixture(t *testing.T, h http.Handler) (*Controller, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	c, err := NewController(APIConfig{Origin: srv.URL, CAPEM: ca, ReadBearer: func(context.Context) (string, error) { return testToken, nil }}, validConfig())
	if err != nil {
		t.Fatal(err)
	}
	c.poll = time.Millisecond
	c.cleanup = time.Second
	return c, srv
}

func TestControllerLifecycle(t *testing.T) {
	for _, mode := range []string{"complete", "failure", "foreign pod", "replacement", "cancelled", "oversized logs", "secret reflection", "uncertain creation", "cleanup conflict"} {
		t.Run(mode, func(t *testing.T) {
			cfg := validConfig()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var name, attempt string
			gone, deleted, logged := false, false, false
			podReads := 0
			c, _ := controllerFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+testToken {
					t.Error("missing operator token")
				}
				jobs := "/apis/batch/v1/namespaces/" + cfg.Namespace + "/jobs"
				pods := "/api/v1/namespaces/" + cfg.Namespace + "/pods"
				job := func() object {
					conditions := []object{}
					if mode != "cancelled" {
						kind := "Complete"
						if mode == "failure" {
							kind = "Failed"
						}
						conditions = append(conditions, object{"type": kind, "status": "True"})
					}
					return object{"apiVersion": "batch/v1", "kind": "Job", "metadata": object{"name": name, "namespace": cfg.Namespace, "uid": "job-uid",
						"labels": object{attemptLabel: attempt, workloadLabel: "true"}}, "status": object{"conditions": conditions}}
				}
				pod := func() object {
					phase, code := "Succeeded", 0
					if mode == "failure" {
						phase, code = "Failed", 7
					}
					uid, owner := "pod-uid", "job-uid"
					if mode == "foreign pod" {
						owner = "other-job"
					}
					if mode == "replacement" && podReads == 2 {
						uid = "replaced-pod"
					}
					return object{"metadata": object{"name": name + "-abcde", "namespace": cfg.Namespace, "uid": uid, "labels": object{attemptLabel: attempt, workloadLabel: "true"},
						"ownerReferences": []object{{"apiVersion": "batch/v1", "kind": "Job", "name": name, "uid": owner, "controller": true}}},
						"status": object{"phase": phase, "containerStatuses": []object{{"name": "workload", "state": object{"terminated": object{"exitCode": code}}}}}}
				}
				encode := func(v any) {
					if err := json.NewEncoder(w).Encode(v); err != nil && ctx.Err() == nil {
						t.Errorf("fake API encode: %v", err)
					}
				}
				switch {
				case r.Method == "POST" && r.URL.Path == jobs:
					var manifest struct{ Metadata kubeMetadata }
					if err := json.NewDecoder(r.Body).Decode(&manifest); err != nil {
						t.Error("invalid Job POST")
					}
					name, attempt = manifest.Metadata.Name, manifest.Metadata.Labels[attemptLabel]
					if !attemptID.MatchString(attempt) || name != "sl-"+attempt {
						t.Error("bad controller-generated name")
					}
					if mode == "uncertain creation" {
						w.WriteHeader(http.StatusServiceUnavailable)
						fmt.Fprint(w, testToken)
						return
					}
					w.WriteHeader(http.StatusCreated)
					encode(job())
				case r.Method == "GET" && r.URL.Path == jobs+"/"+name:
					if gone {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					if mode == "cancelled" && !deleted {
						cancel()
						return
					}
					encode(job())
				case r.Method == "DELETE" && r.URL.Path == jobs+"/"+name:
					deleted = true
					var opts struct {
						PropagationPolicy string
						Preconditions     struct{ UID string }
					}
					err := json.NewDecoder(r.Body).Decode(&opts)
					if err != nil || opts.PropagationPolicy != "Foreground" || opts.Preconditions.UID != "job-uid" {
						t.Error("cleanup not UID-preconditioned foreground")
					}
					if mode == "cleanup conflict" {
						w.WriteHeader(http.StatusConflict)
						fmt.Fprint(w, testToken)
						return
					}
					gone = true
					encode(object{"kind": "Status"})
				case r.URL.Path == pods:
					if r.URL.Query().Get("labelSelector") != attemptLabel+"="+attempt {
						t.Error("unexpected selector")
					}
					encode(object{"items": []object{pod()}})
				case r.URL.Path == pods+"/"+name+"-abcde":
					podReads++
					encode(pod())
				case r.URL.Path == pods+"/"+name+"-abcde/log":
					logged = true
					if r.URL.Query().Get("container") != "workload" {
						t.Error("did not constrain log container")
					}
					out := "hello isolated world\n"
					if mode == "oversized logs" {
						out = strings.Repeat("x", maxLogs+1)
					}
					if mode == "secret reflection" {
						out = testToken
					}
					fmt.Fprint(w, out)
				default:
					t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			result, err := c.Run(ctx)
			wantOK := mode == "complete" || mode == "failure"
			if wantOK {
				code := 0
				if mode == "failure" {
					code = 7
				}
				if err != nil || result.ExitCode != code || string(result.Logs) != "hello isolated world\n" {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else if err == nil || len(result.Logs) != 0 || strings.Contains(err.Error(), testToken) {
				t.Fatalf("failure not closed: result=%+v err=%v", result, err)
			}
			if !deleted {
				t.Error("Job not cleaned after terminal/aborted operation")
			}
			if (mode == "foreign pod" || mode == "cancelled" || mode == "uncertain creation") && logged {
				t.Error("read logs without verified workload")
			}
		})
	}
}

func TestControllerRequiresPinnedTLSAndRefusesRedirect(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("forwarded credential to redirect target") }))
	defer destination.Close()
	c, srv := controllerFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusTemporaryRedirect)
	}))
	if _, err := c.Run(context.Background()); err == nil {
		t.Fatal("accepted redirect")
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	for _, origin := range []string{"http://example.test", "https://user:password@example.test", "https://example.test/subpath", "https://example.test?x=y", "https://example.test/#", "https://example.test/%2f"} {
		if _, err := NewController(APIConfig{Origin: origin, CAPEM: ca, ReadBearer: c.readBearer}, validConfig()); err == nil {
			t.Errorf("accepted invalid origin %q", origin)
		}
	}
	if _, err := NewController(APIConfig{Origin: srv.URL, ReadBearer: c.readBearer}, validConfig()); err == nil {
		t.Fatal("accepted missing pinned CA")
	}
	c.readBearer = func(context.Context) (string, error) { return "invalid\nbearer", nil }
	if _, err := c.Run(context.Background()); err == nil {
		t.Fatal("accepted malformed bearer")
	}
}
