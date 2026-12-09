package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const legacyWorkerPath = "/api/v1/ci/runner-job"
const poolWorkerPath = "/api/v1/ci/pool-worker-job"

var (
	errNoServerJob   = errors.New("no SourceLab job ready")
	errWorkerRevoked = errors.New("SourceLab rejected runner credential")
	errJobLeaseLost  = errors.New("SourceLab job lease expired or changed")
)

type serverAssignment struct {
	ID               string `json:"id"`
	Lease            string `json:"lease"`
	RepositoryID     string `json:"repository_id"`
	NativeID         string `json:"native_repository_id"`
	Branch           string `json:"branch_id"`
	Revision         string `json:"revision"`
	OutputCapability string `json:"output_capability"`
}

func (s *service) callJobAPI(ctx context.Context, action, id, lease, result string, out *serverAssignment) error {
	token, err := s.c.readRunnerToken()
	if err != nil {
		return errWorkerRevoked
	}
	payload, _ := json.Marshal(map[string]string{"action": action, "id": id, "lease": lease, "result": result})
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
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == 401 || res.StatusCode == 403:
		return errWorkerRevoked
	case res.StatusCode == 409:
		return errJobLeaseLost
	case res.StatusCode == 204 && out != nil:
		return errNoServerJob
	case res.StatusCode == 204:
		return nil
	case res.StatusCode == 200 && out != nil:
		b, err := io.ReadAll(io.LimitReader(res.Body, 4097))
		if err != nil || len(b) > 4096 || json.Unmarshal(b, out) != nil {
			return errors.New("invalid job assignment")
		}
		return nil
	default:
		return fmt.Errorf("job API HTTP %d", res.StatusCode)
	}
}

func (s *service) claim(ctx context.Context) error {
	var a serverAssignment
	if err := s.callJobAPI(ctx, "claim", "", "", "", &a); err != nil {
		return err
	}
	if !uuidID(a.ID) || !uuidID(a.Lease) || a.RepositoryID != s.c.RepositoryID || a.NativeID != s.c.LoreRepositoryID ||
		!hexID(a.Branch, 32) || !hexID(a.Revision, 64) {
		return errors.New("job assignment does not match this runner's verified repository")
	}
	if s.c.poolJobs() && a.OutputCapability != "" {
		return errors.New("pooled job assignment advertises unsupported managed output")
	}
	now := s.now().UTC()
	return s.q.enqueueJob(job{ID: a.ID, Lease: a.Lease, OutputCapability: a.OutputCapability, Branch: a.Branch, Revision: a.Revision, State: "queued", Created: now, Updated: now}, now)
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
	if err == nil && ctx.Err() == nil && !s.c.poolJobs() && j.OutputCapability == managedOutputCapability {
		if outputErr := s.publishJobOutputs(ctx, j); outputErr != nil {
			s.logger.Printf("runner delivery %s: optional managed output was not published; local copies were retained", j.ID)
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
