package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

const legacyWorkerPath = "/api/v1/ci/runner-job"
const pipelineDAGV1 = "dag-v1"

const poolWorkerPath = "/api/v1/ci/pool-worker-job"

var (
	errDAGOutputProtocolUnavailable = errors.New("SourceLab does not recognise the pipeline output protocol")
	errDAGProtocolUnavailable       = errors.New("SourceLab does not recognise the pipeline job protocol")
	errNoServerJob                  = errors.New("no SourceLab job ready")
	errWorkerRevoked                = errors.New("SourceLab rejected runner credential")
	errJobLeaseLost                 = errors.New("SourceLab job lease expired or changed")
	errVariableProtocolUnavailable  = errors.New("SourceLab does not recognise the CI variable claim protocol")
)

type serverAssignment struct {
	PipelineProtocol string `json:"pipeline_protocol,omitempty"`
	PipelineJob      string `json:"pipeline_job,omitempty"`
	CacheKeyDigest   string `json:"cache_key_digest,omitempty"`
	PipelineDigest   string `json:"pipeline_digest,omitempty"`
	PipelineApproval string `json:"pipeline_approval,omitempty"`
	VariablesVersion int    `json:"variables_version"`
	ID               string `json:"id"`
	Lease            string `json:"lease"`
	RepositoryID     string `json:"repository_id"`
	NativeID         string `json:"native_repository_id"`
	Branch           string `json:"branch_id"`
	Revision         string `json:"revision"`
	OutputCapability string `json:"output_capability"`
}

func (s *service) callJobAPI(ctx context.Context, action, id, lease, result string, out any) error {
	return s.callJobAPIWithVariables(ctx, action, id, lease, result, out, 0)
}

func (s *service) callJobAPIWithVariables(ctx context.Context, action, id, lease, result string, out any, checkoutVersion int) error {
	token, err := s.c.readRunnerToken()
	if err != nil {
		return errWorkerRevoked
	}
	fields := map[string]any{"action": action, "id": id, "lease": lease, "result": result}
	if s.c.sharedJobs() && action == "claim" {
		// The configured shared worker describes its actual compiled runtime
		// and the only executor this worker runs. No job or operator TOML
		// setting can advertise an executor this process does not provide.
		if runtime.GOOS != "linux" {
			return errors.New("shared runner claim requires a Linux worker")
		}
		executor, arch := "docker", runtime.GOARCH
		if s.c.kubernetesExecutor() {
			if s.kubernetes == nil || !s.kubernetes.ready {
				return errors.New("Kubernetes startup admission not verified")
			}
			executor, arch = "kubernetes", kubernetesWorkloadArch
		}
		fields = map[string]any{"action": action, "executor": executor, "os": "linux", "arch": arch}
		if s.canClaimPipelineJobs() {
			fields["pipeline_protocol"] = pipelineDAGV1
			if s.canClaimDAGManagedOutput() {
				fields["pipeline_output"] = dagOutputCapability
			}
		}
		if executor == "docker" && s.variablesV1 {
			fields["variables_version"] = ciVariablesV1
		}
	}
	if action == "checkout" {
		if !s.c.sharedJobs() || !uuidID(id) || !uuidID(lease) {
			return errJobLeaseLost
		}
		delete(fields, "result")
		if checkoutVersion != 0 {
			if checkoutVersion != ciVariablesV1 || !s.variablesV1 || s.c.kubernetesExecutor() {
				return errors.New("leased CI variables are unavailable on this executor")
			}
			fields["variables_version"] = checkoutVersion
		}
	}
	payload, _ := json.Marshal(fields)
	path := legacyWorkerPath
	if s.c.poolJobs() {
		path = poolWorkerPath
	}
	url := strings.TrimRight(s.c.SourceLabURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if s.c.windowsPipeline() {
		req.Header.Set(windowsPipelineHeader, "1")
		if s.c.windowsOutputs() {
			req.Header.Set(windowsOutputHeader, windowsOutputProtocol)
		}
	}
	if s.canClaimPipelineJobs() {
		req.Header.Set(pipeline.DAGApprovalHeader, pipeline.DAGApprovalHeaderValue)
	}
	if action == "claim" && s.c.PipelineCache && s.canClaimPipelineJobs() {
		digest, ok := cacheBuildImageDigest(s.c.Image)
		if !ok {
			return errPipelineCacheUnavailable
		}
		req.Header.Set(pipeline.CacheClaimHeader, "1")
		req.Header.Set(pipeline.CacheImageHeader, digest)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return errors.New("SourceLab job request failed")
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == 401 || res.StatusCode == 403:
		return errWorkerRevoked
	case res.StatusCode == 409:
		return errJobLeaseLost
	case action == "claim" && fields["pipeline_output"] == dagOutputCapability && (res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnprocessableEntity):
		return errDAGOutputProtocolUnavailable
	case action == "claim" && fields["pipeline_protocol"] == pipelineDAGV1 &&
		(res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnprocessableEntity):
		return errDAGProtocolUnavailable
	case action == "claim" && fields["variables_version"] == ciVariablesV1 &&
		(res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnprocessableEntity):
		// Old SourceLab installations reject any unknown JSON fields. Only
		// downgrade an unassigned claim, never a negotiated checkout.
		return errVariableProtocolUnavailable
	case res.StatusCode == 204 && out != nil:
		return errNoServerJob
	case res.StatusCode == 204:
		return nil
	case res.StatusCode == 200 && out != nil:
		limit := 4096
		if action == "checkout" && checkoutVersion == ciVariablesV1 {
			limit = maxVariableCheckoutResponse
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, int64(limit+1)))
		if err != nil || len(b) > limit || !utf8.Valid(b) || json.Unmarshal(b, out) != nil {
			return errors.New("invalid job assignment")
		}
		return nil
	default:
		return fmt.Errorf("job API HTTP %d", res.StatusCode)
	}
}

func (s *service) canClaimPipelineJobs() bool {
	return s.c.sharedJobs() && s.c.RepositoryPipeline && !s.c.kubernetesExecutor() && !s.dagUnsupported
}

func (s *service) canClaimDAGManagedOutput() bool {
	return s.canClaimPipelineJobs() && !s.dagOutputUnsupported && (s.c.PublishLogs || s.c.PublishArtifacts)
}

func (s *service) claim(ctx context.Context) error {

	var a serverAssignment
	err := s.callJobAPI(ctx, "claim", "", "", "", &a)
	if errors.Is(err, errDAGOutputProtocolUnavailable) {
		s.dagOutputUnsupported = true
		err = s.callJobAPI(ctx, "claim", "", "", "", &a)
	}
	if errors.Is(err, errDAGProtocolUnavailable) {
		s.dagUnsupported = true
		err = s.callJobAPI(ctx, "claim", "", "", "", &a)
	}
	if errors.Is(err, errVariableProtocolUnavailable) {
		s.variablesV1 = false
		if s.logger != nil {
			s.logger.Print("SourceLab does not accept CI variable claims; using legacy jobs until Runner restarts")
		}
		err = s.callJobAPI(ctx, "claim", "", "", "", &a)
	}
	if err != nil {
		return err
	}
	if !uuidID(a.ID) || !uuidID(a.Lease) || !s.validAssignmentRepository(a) ||
		!hexID(a.Branch, 32) || !hexID(a.Revision, 64) {
		return errors.New("job assignment does not match this runner's verified repository")
	}
	if a.VariablesVersion != 0 && (a.VariablesVersion != ciVariablesV1 || !s.variablesV1 || !s.c.sharedJobs() || s.c.kubernetesExecutor()) {
		return errors.New("job assignment advertises unsupported CI variable inputs")
	}

	now := s.now().UTC()
	j := job{PipelineProtocol: a.PipelineProtocol, PipelineJob: a.PipelineJob, PipelineDigest: a.PipelineDigest, PipelineApproval: a.PipelineApproval, CacheKeyDigest: a.CacheKeyDigest, VariablesVersion: a.VariablesVersion, ID: a.ID, Lease: a.Lease, OutputCapability: a.OutputCapability, Branch: a.Branch, Revision: a.Revision, State: "queued", Created: now, Updated: now}
	if s.c.sharedJobs() {
		j.RepositoryID, j.NativeID = a.RepositoryID, a.NativeID
	}
	if s.c.poolJobs() && a.OutputCapability != "" && (!s.canClaimDAGManagedOutput() || !validDAGManagedOutput(s.c, j)) {
		return errors.New("pooled job assignment advertises unsupported managed output")
	}
	if !validPipelineAssignment(s.c, j) || (a.PipelineProtocol != "" && !s.canClaimPipelineJobs() && !s.c.windowsPipeline()) {
		return errors.New("invalid or unnegotiated pipeline job assignment")
	}
	return s.q.enqueueJob(j, now)
}

func (s *service) validAssignmentRepository(a serverAssignment) bool {
	if s.c.sharedJobs() {
		return uuidID(a.RepositoryID) && hexID(a.NativeID, 32)
	}
	return a.RepositoryID == s.c.RepositoryID && a.NativeID == s.c.LoreRepositoryID
}

func (s *service) executeLeased(parent context.Context, j *job) (string, string, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	id, lease := j.ID, j.Lease
	if err := s.callJobAPI(ctx, "heartbeat", id, lease, "", nil); err != nil {
		return "cancelled", "SourceLab could not confirm the job lease", nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(20 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if err := s.callJobAPI(ctx, "heartbeat", id, lease, "", nil); err != nil {
				cancel()
				return
			}
		}
	}()
	state, msg, err := s.execute(ctx, j)
	if err == nil && ctx.Err() == nil && state != "cancelled" && s.serverJobOutputsEnabled(*j) {
		if outputErr := s.publishCompletedJobOutputs(ctx, j, state); outputErr != nil {
			if s.c.windowsOutputs() {
				state, msg = "failure", "SourceLab could not accept the configured Windows outputs; see the local runner log"
			}
			s.logger.Printf("runner delivery %s: managed output was not published; local copies were retained", j.ID)
		}
	}
	cancel()
	<-done
	return state, msg, err
}

func (s *service) reportServerJob(ctx context.Context, j *job, now time.Time) {
	err := s.callJobAPI(ctx, "finish", j.ID, j.Lease, j.Result, nil)
	if ctx.Err() != nil {
		return
	}
	j.Updated = now
	j.Attempts++
	switch {
	case err == nil:
		j.State, j.Next = "reported", time.Time{}
	case errors.Is(err, errWorkerRevoked) || errors.Is(err, errJobLeaseLost) || j.Attempts >= maxReportAttempts:
		j.State, j.Next = "report_failed", time.Time{}
	default:
		j.Next = now.Add(5 * time.Second)
	}
}

func (s *service) serverJobOutputsEnabled(j job) bool {
	if s.native != nil {
		return s.c.windowsOutputs() && j.OutputCapability == windowsOutputProtocol && dedicatedWindowsJob(s.c, j)
	}
	return s.native == nil && (!s.c.poolJobs() && j.OutputCapability == managedOutputCapability || validDAGManagedOutput(s.c, j))
}
