package kubernetesexecutor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrCleanupUnverified means the worker must stop intake pending recovery.
var ErrCleanupUnverified = errors.New("Kubernetes foreground cleanup could not be verified")

const maxAPIResponse = 2 << 20
const maxLogs = 1 << 20
const attemptLabel = "sourcelab.dev/attempt"

// APIConfig is supplied by a trusted operator, never a pipeline. CAPEM must
// contain the API server's CA; system trust and ambient proxies are not used.
// ReadBearer must obtain the current credential from a private operator-managed
// source and honour context cancellation. The workload never receives it.
type APIConfig struct {
	Origin     string
	CAPEM      []byte
	ReadBearer func(context.Context) (string, error)
}

type Controller struct {
	api        *http.Client
	origin     string
	caPEM      []byte
	spec       Config
	readBearer func(context.Context) (string, error)
	poll       time.Duration
	cleanup    time.Duration
}

func NewController(cfg APIConfig, spec Config) (*Controller, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || strings.Contains(cfg.Origin, "#") || u.Opaque != "" {
		return nil, errors.New("Kubernetes API requires an operator-pinned HTTPS origin")
	}
	if cfg.ReadBearer == nil {
		return nil, errors.New("Kubernetes API requires an operator-managed credential source")
	}
	roots := x509.NewCertPool()
	if len(cfg.CAPEM) > 128<<10 || !roots.AppendCertsFromPEM(cfg.CAPEM) {
		return nil, errors.New("Kubernetes API requires an explicit valid CA")
	}
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 5 * time.Second, IdleConnTimeout: 30 * time.Second,
		MaxIdleConns: 4, MaxIdleConnsPerHost: 4, MaxConnsPerHost: 8, ForceAttemptHTTP2: true,
		MaxResponseHeaderBytes: 32 << 10, DisableCompression: true,
	}
	return &Controller{
		api:    &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		origin: "https://" + u.Host, caPEM: slices.Clone(cfg.CAPEM), spec: spec, readBearer: cfg.ReadBearer, poll: time.Second, cleanup: 25 * time.Second,
	}, nil
}

type kubeMetadata struct {
	Name              string
	Namespace         string
	UID               string
	Labels            map[string]string
	DeletionTimestamp *string
	OwnerReferences   []struct {
		APIVersion, Kind, Name, UID string
		Controller                  *bool
	}
}
type kubeJob struct {
	APIVersion, Kind string
	Metadata         kubeMetadata
	Status           struct {
		Conditions []struct{ Type, Status string }
	}
}
type kubePod struct {
	Metadata kubeMetadata
	Status   struct {
		Phase             string
		ContainerStatuses []struct {
			Name  string
			State struct {
				Terminated *struct{ ExitCode *int }
				Running    *struct{}
			}
		}
	}
}
type kubePodList struct {
	Metadata struct{ Continue string }
	Items    []kubePod
}

type apiStatusError struct{ status int }

func (e apiStatusError) Error() string {
	return fmt.Sprintf("Kubernetes API returned HTTP %d", e.status)
}
func isMissing(err error) bool {
	var s apiStatusError
	return errors.As(err, &s) && s.status == http.StatusNotFound
}

func validBearer(token string) bool {
	if len(token) == 0 || len(token) > 8192 {
		return false
	}
	for _, r := range token {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("-._~+/=", r)) {
			return false
		}
	}
	return true
}

func (c *Controller) request(ctx context.Context, method, path string, body []byte, limit int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token, err := c.readBearer(ctx)
	if err != nil || !validBearer(token) {
		return nil, errors.New("Kubernetes API credential unavailable")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid Kubernetes API request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.api.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Kubernetes API transport failed")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, apiStatusError{res.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if err != nil {
		return nil, errors.New("reading Kubernetes API response failed")
	}
	if len(data) > limit {
		return nil, errors.New("Kubernetes API response exceeded limit")
	}
	// In particular, a log response must never emit the current controller token.
	if bytes.Contains(data, []byte(token)) {
		return nil, errors.New("Kubernetes API response contained controller credential")
	}
	return data, nil
}

func (c *Controller) jobs() string { return "/apis/batch/v1/namespaces/" + c.spec.Namespace + "/jobs" }
func (c *Controller) pods() string { return "/api/v1/namespaces/" + c.spec.Namespace + "/pods" }
func apiDecode[T any](c *Controller, ctx context.Context, method, path string, body []byte) (T, error) {
	var result T
	data, err := c.request(ctx, method, path, body, maxAPIResponse)
	if err != nil {
		return result, err
	}
	if json.Unmarshal(data, &result) != nil {
		return result, errors.New("invalid Kubernetes API response")
	}
	return result, nil
}

func (c *Controller) verifiesJob(job kubeJob, name, attempt, uid string) bool {
	m := job.Metadata
	return job.APIVersion == "batch/v1" && job.Kind == "Job" && m.Name == name && m.Namespace == c.spec.Namespace &&
		m.UID != "" && (uid == "" || m.UID == uid) && m.Labels[attemptLabel] == attempt && m.Labels[workloadLabel] == "true"
}

func (c *Controller) verifyPod(pod kubePod, job kubeMetadata, attempt string) bool {
	m := pod.Metadata
	if m.Namespace != job.Namespace || !dnsLabel.MatchString(m.Name) || m.UID == "" || m.DeletionTimestamp != nil ||
		m.Labels[attemptLabel] != attempt || m.Labels[workloadLabel] != "true" {
		return false
	}
	if len(m.OwnerReferences) != 1 {
		return false
	}
	o := m.OwnerReferences[0]
	return o.APIVersion == "batch/v1" && o.Kind == "Job" && o.Name == job.Name && o.UID == job.UID && o.Controller != nil && *o.Controller
}

func (c *Controller) getOwnedPod(ctx context.Context, job kubeMetadata, attempt string) (*kubePod, error) {
	q := url.Values{"labelSelector": {attemptLabel + "=" + attempt}, "limit": {"8"}}
	page, err := apiDecode[kubePodList](c, ctx, http.MethodGet, c.pods()+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if page.Metadata.Continue != "" || len(page.Items) > 1 {
		return nil, errors.New("ambiguous Kubernetes workload pods")
	}
	if len(page.Items) == 0 {
		return nil, nil
	}
	if !c.verifyPod(page.Items[0], job, attempt) {
		return nil, errors.New("Kubernetes workload pod ownership mismatch")
	}
	return &page.Items[0], nil
}

func (c *Controller) logs(ctx context.Context, job kubeMetadata, pod kubePod, attempt string) ([]byte, error) {
	path := c.pods() + "/" + pod.Metadata.Name
	verify := func() error {
		now, err := apiDecode[kubePod](c, ctx, http.MethodGet, path, nil)
		if err != nil {
			return err
		}
		if !c.verifyPod(now, job, attempt) || now.Metadata.UID != pod.Metadata.UID || now.Metadata.Name != pod.Metadata.Name {
			return errors.New("Kubernetes workload pod was replaced")
		}
		return nil
	}
	if err := verify(); err != nil {
		return nil, err
	}
	q := url.Values{"container": {"workload"}, "limitBytes": {strconv.Itoa(maxLogs)}}
	data, err := c.request(ctx, http.MethodGet, path+"/log?"+q.Encode(), nil, maxLogs)
	if err != nil {
		return nil, err
	}
	// The Kubernetes log API addresses pods by name, not UID. Never publish
	// buffered bytes unless the identical pod still exists after the read.
	if err := verify(); err != nil {
		return nil, err
	}
	return data, nil
}

func (c *Controller) deleteJob(ctx context.Context, job kubeMetadata) error {
	body, err := json.Marshal(object{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Foreground", "preconditions": object{"uid": job.UID}})
	if err != nil {
		return err
	}
	_, err = c.request(ctx, http.MethodDelete, c.jobs()+"/"+job.Name, body, maxAPIResponse)
	if isMissing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for {
		current, err := apiDecode[kubeJob](c, ctx, http.MethodGet, c.jobs()+"/"+job.Name, nil)
		if isMissing(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.Metadata.Namespace != job.Namespace || current.Metadata.Name != job.Name || current.Metadata.UID == "" {
			return errors.New("Kubernetes foreground cleanup could not verify Job identity")
		}
		if current.Metadata.UID != job.UID {
			return nil
		}
		if err := waitPoll(ctx, c.poll); err != nil {
			return err
		}
	}
}
func waitPoll(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// JobResult holds bounded terminal workload output. Nonzero workload exits are
// represented by ExitCode, not by transport errors.
type JobResult struct {
	ExitCode int
	Logs     []byte
}

// Run starts the fixed operator-configured Job, polls for its terminal state,
// and removes it. The supplied context must be cancelled on lease loss.
// This does not stage checkout data, release the image's input gate, or
// advertise an executor. Only an already self-contained trusted fixture runs.
func (c *Controller) Run(ctx context.Context) (JobResult, error) { return c.run(ctx, nil) }

func (c *Controller) run(ctx context.Context, start func(context.Context, kubeMetadata, kubePod, string) error) (result JobResult, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.spec.DeadlineSeconds)*time.Second)
	defer cancel()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return result, errors.New("Kubernetes attempt generation failed")
	}
	attempt := hex.EncodeToString(nonce[:])
	name := "sl-" + attempt
	body, err := JobRequest(c.spec, attempt)
	if err != nil {
		return result, err
	}
	job, err := apiDecode[kubeJob](c, ctx, http.MethodPost, c.jobs(), body)
	if err != nil || !c.verifiesJob(job, name, attempt, "") {
		// A POST can be committed before the connection is interrupted. Recover the
		// UID through the unguessable name and controller labels. Never delete an
		// unverified or pre-existing Job if the API reports an explicit rejection.
		var status apiStatusError
		if !errors.As(err, &status) || status.status >= 500 {
			cleanupCtx, stop := context.WithTimeout(context.Background(), c.cleanup)
			defer stop()
			recovered, lookupErr := apiDecode[kubeJob](c, cleanupCtx, http.MethodGet, c.jobs()+"/"+name, nil)
			if lookupErr == nil && c.verifiesJob(recovered, name, attempt, "") {
				if cleanErr := c.deleteJob(cleanupCtx, recovered.Metadata); cleanErr != nil {
					return result, errors.Join(ErrCleanupUnverified, cleanErr)
				}
			} else {
				return result, ErrCleanupUnverified
			}
		}
		if err != nil {
			return result, err
		}
		return result, errors.New("Kubernetes Job creation returned unexpected identity")
	}
	identity := job.Metadata
	startedUID := ""
	defer func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), c.cleanup)
		defer stop()
		if cleanErr := c.deleteJob(cleanupCtx, identity); cleanErr != nil {
			err = errors.Join(err, errors.Join(ErrCleanupUnverified, cleanErr))
			result = JobResult{}
		} else if err == nil && ctx.Err() != nil {
			err = ctx.Err()
			result = JobResult{}
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		current, err := apiDecode[kubeJob](c, ctx, http.MethodGet, c.jobs()+"/"+name, nil)
		if err != nil {
			return result, err
		}
		if !c.verifiesJob(current, name, attempt, identity.UID) || current.Metadata.DeletionTimestamp != nil {
			return result, errors.New("Kubernetes Job ownership mismatch or deletion started")
		}
		complete, failed := false, false
		for _, condition := range current.Status.Conditions {
			if condition.Status != "True" {
				continue
			}
			complete = complete || condition.Type == "Complete"
			failed = failed || condition.Type == "Failed"
		}
		if complete && failed {
			return result, errors.New("Kubernetes Job has inconsistent terminal conditions")
		}
		if complete || failed {
			if start != nil && startedUID == "" {
				return result, errors.New("Kubernetes Job finished before gated workload started")
			}
			pod, err := c.getOwnedPod(ctx, identity, attempt)
			if err != nil {
				return result, err
			}
			if pod == nil || (startedUID != "" && pod.Metadata.UID != startedUID) || (complete && pod.Status.Phase != "Succeeded") || (failed && pod.Status.Phase != "Failed") {
				return result, errors.New("Kubernetes Job finished without matching terminal workload pod")
			}
			statuses := pod.Status.ContainerStatuses
			if len(statuses) != 1 || statuses[0].Name != "workload" || statuses[0].State.Terminated == nil || statuses[0].State.Terminated.ExitCode == nil {
				return result, errors.New("Kubernetes Job finished without verified workload exit")
			}
			code := *statuses[0].State.Terminated.ExitCode
			if code < 0 || code > 255 || (complete && code != 0) || (failed && code == 0) {
				return result, errors.New("Kubernetes Job and workload exit disagree")
			}
			data, err := c.logs(ctx, identity, *pod, attempt)
			if err != nil {
				return result, err
			}
			if err := ctx.Err(); err != nil {
				return result, err
			}
			return JobResult{ExitCode: code, Logs: data}, nil
		}
		if start != nil && startedUID == "" {
			pod, err := c.getOwnedPod(ctx, identity, attempt)
			if err != nil {
				return result, err
			}
			if pod != nil && podRunning(*pod) {
				if err := start(ctx, identity, *pod, attempt); err != nil {
					return result, err
				}
				startedUID = pod.Metadata.UID
			}
		}
		if err := waitPoll(ctx, c.poll); err != nil {
			return result, err
		}
	}
}
