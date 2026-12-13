package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

func repositoryPipelineCommand(checkout string) ([]string, error) {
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
	return decodePipeline(raw)
}

func decodePipeline(raw []byte) ([]string, error) {
	plan, err := pipeline.Parse(raw)
	if err != nil {
		return nil, err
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
