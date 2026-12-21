package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

var leasedPipelineJobName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,31}$`)

func validPipelineAssignment(c Config, j job) bool {
	if c.windowsPipeline() || j.PipelineProtocol == windowsPipelineProtocol {
		return c.windowsPipeline() && j.PipelineProtocol == windowsPipelineProtocol &&
			hexID(j.PipelineDigest, 64) && j.PipelineJob == "" && j.PipelineApproval == "" && j.CacheKeyDigest == "" &&
			j.OutputCapability == c.windowsOutputCapability() && j.VariablesVersion == 0
	}
	if j.PipelineProtocol == "" {
		return j.PipelineJob == "" && j.PipelineDigest == "" && j.PipelineApproval == "" && j.CacheKeyDigest == ""
	}
	if !c.RepositoryPipeline || !c.sharedJobs() || c.kubernetesExecutor() ||
		!leasedPipelineJobName.MatchString(j.PipelineJob) || !hexID(j.PipelineDigest, 64) {
		return false
	}
	switch j.PipelineProtocol {
	case pipelineDAGV1:
		return j.PipelineApproval == "" && j.CacheKeyDigest == ""
	case pipeline.DAGApprovalProtocol:
		return j.CacheKeyDigest == "" && j.OutputCapability == "" && j.VariablesVersion == 0 &&
			(j.PipelineApproval == "" || uuidID(j.PipelineApproval))
	case pipeline.CacheProtocol:
		return j.PipelineApproval == "" && c.PipelineCache && c.ArtifactMiB == 0 && j.VariablesVersion == 0 && j.OutputCapability == "" &&
			(j.CacheKeyDigest == "" || hexID(j.CacheKeyDigest, 64))
	default:
		return false
	}
}

func pipelineCommandForJob(checkout string, j job) ([]string, error) {
	switch j.PipelineProtocol {
	case "":
		if j.PipelineApproval == "" && j.CacheKeyDigest == "" {
			return repositoryPipelineCommand(checkout)
		}
	case pipelineDAGV1:
		if j.PipelineApproval == "" && j.CacheKeyDigest == "" {
			return pinnedPipelineJobCommand(checkout, j.PipelineJob, j.PipelineDigest)
		}
	case pipeline.DAGApprovalProtocol:
		if j.CacheKeyDigest == "" {
			return pinnedPipelineJobWithApproval(checkout, j.PipelineJob, j.PipelineDigest, j.PipelineApproval)
		}
	case pipeline.CacheProtocol:
		if j.PipelineApproval == "" {
			return pinnedPipelineCacheCommand(checkout, j)
		}
	}
	return nil, errors.New("unsupported pipeline assignment protocol")
}

func repositoryPipelineCommand(checkout string) ([]string, error) {
	raw, err := readRepositoryPipeline(checkout)
	if err != nil {
		return nil, err
	}
	return decodePipeline(raw)
}

// pinnedPipelineJobCommand accepts only one named v2 job from the verified
// checkout definition. An older whole-run command cannot be substituted for
// a lease whose plan is missing, mismatched, or no longer decodes.
func pinnedPipelineJobCommand(checkout, jobName, digest string) ([]string, error) {
	return pinnedPipelineJobWithApproval(checkout, jobName, digest, "")
}

func pinnedPipelineJobWithApproval(checkout, jobName, digest, approval string) ([]string, error) {
	plan, err := readPinnedPipeline(checkout, digest)
	if err != nil {
		return nil, err
	}
	if plan.Version == 2 && jobName != "" {
		for _, job := range plan.Jobs {
			if job.Name == jobName {
				if job.RequiresApproval && !uuidID(approval) || !job.RequiresApproval && approval != "" {
					return nil, errors.New("leased job does not match its required deployment approval")
				}
				return pipelineBuildCommand([]pipeline.Job{job}), nil
			}
		}
	}
	return nil, errors.New("the leased job is not present in the pinned version 2 pipeline")
}

func readPinnedPipeline(checkout, digest string) (pipeline.Plan, error) {
	raw, err := readRepositoryPipeline(checkout)
	if err != nil {
		return pipeline.Plan{}, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != digest {
		return pipeline.Plan{}, errors.New("the pinned pipeline definition does not match the leased plan")
	}
	return pipeline.Parse(raw)
}

func pinnedPipelineCacheCommand(checkout string, leased job) ([]string, error) {
	plan, err := readPinnedPipeline(checkout, leased.PipelineDigest)
	if err != nil {
		return nil, err
	}
	if plan.Version == pipeline.CachePlanVersion {
		for _, job := range plan.Jobs {
			if job.Name == leased.PipelineJob && pipeline.CacheKeyDigest(job.CacheKey) == leased.CacheKeyDigest {
				return pipelineBuildCommand([]pipeline.Job{job}), nil
			}
		}
	}
	return nil, errors.New("the cache-enabled job does not match its pinned version 3 lease")
}

func readRepositoryPipeline(checkout string) ([]byte, error) {
	path := filepath.Join(checkout, pipeline.Filename)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > pipeline.MaxBytes {
		return nil, errors.New("expected a regular .sourcelab-ci.yml at the repository root, up to 32 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("could not open the pinned .sourcelab-ci.yml")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, pipeline.MaxBytes+1))
	if err != nil || len(raw) > pipeline.MaxBytes {
		return nil, errors.New("could not read a bounded .sourcelab-ci.yml")
	}
	return raw, nil
}

func decodePipeline(raw []byte) ([]string, error) {
	plan, err := pipeline.Parse(raw)
	if err != nil {
		return nil, err
	}
	if plan.RequiresApproval() {
		return nil, errors.New("approval-gated pipelines require independently leased jobs")
	}
	if plan.Version == pipeline.CachePlanVersion {
		return nil, errors.New("cache-enabled plans require an exact named-job lease")
	}
	return pipelineBuildCommand(plan.Jobs), nil
}

func pipelineBuildCommand(plan []pipeline.Job) []string {
	result := []string{"/bin/sh", "-ec", "", "sourcelab-pipeline"}
	var script strings.Builder
	var stage string
	for _, job := range plan {
		// Only validated identifiers are used in the generated labels.
		if job.Stage != stage {
			stage = job.Stage
			_, _ = fmt.Fprintf(&script, "printf 'Pipeline stage %s\\n' >&2\n", stage)
		}
		if job.Name != "" {
			_, _ = fmt.Fprintf(&script, "printf 'Pipeline job %s\\n' >&2\n", job.Name)
		}
		for i, args := range job.Steps {
			_, _ = fmt.Fprintf(&script, "printf 'Pipeline step %d/%d\\n' >&2\n", i+1, len(job.Steps))
			_, _ = fmt.Fprintf(&script, "(\"${1}\"")
			for j := 2; j <= len(args); j++ {
				_, _ = fmt.Fprintf(&script, " \"${%d}\"", j)
			}
			_, _ = fmt.Fprintf(&script, ")\nshift %d\n", len(args))
			result = append(result, args...)
		}
	}
	result[2] = script.String()
	return result
}
