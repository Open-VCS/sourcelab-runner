package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

const pipelineName = ".sourcelab-ci.yml"
const pipelineMaxBytes = 32 << 10

func validBuildCommand(args []string) bool {
	if len(args) == 0 || len(args) > 32 || args[0] == "" {
		return false
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) || len(arg) > 4096 {
			return false
		}
	}
	return true
}

func repositoryPipelineCommand(checkout string) ([]string, error) {
	path := filepath.Join(checkout, pipelineName)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > pipelineMaxBytes {
		return nil, errors.New("expected a regular .sourcelab-ci.yml at the repository root, up to 32 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("could not open the pinned .sourcelab-ci.yml")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, pipelineMaxBytes+1))
	if err != nil || len(raw) > pipelineMaxBytes {
		return nil, errors.New("could not read a bounded .sourcelab-ci.yml")
	}
	return decodePipeline(raw)
}

type pipelineJob struct {
	name  string
	stage string
	needs []string
	steps [][]string
}

const (
	maxPipelineStages = 8
	maxPipelineJobs   = 16
	maxPipelineSteps  = 32
)

var (
	pipelineIdentifier = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,31}$`)
	errPipeline        = errors.New("invalid pipeline: expected one YAML document with version 1 steps or version 2 stages and jobs; unknown, duplicate, and unsupported fields are not accepted")
	errPipelineStages  = errors.New("invalid pipeline: expected 1–8 distinct stages, each with at least one job")
	errPipelineJobs    = errors.New("invalid pipeline: expected 1–16 named jobs in declared stages, each with 1–16 literal steps (32 total)")
	errPipelineNeeds   = errors.New("invalid pipeline: job dependencies must be distinct jobs in the same or an earlier stage, without cycles")
)

func decodePipeline(raw []byte) ([]string, error) {
	if len(raw) > pipelineMaxBytes {
		return nil, errPipeline
	}
	d := yaml.NewDecoder(bytes.NewReader(raw))
	var root, extra yaml.Node
	if d.Decode(&root) != nil || len(root.Content) != 1 || !errors.Is(d.Decode(&extra), io.EOF) {
		return nil, errPipeline
	}
	fields, ok := pipelineMapping(root.Content[0], "version", "steps", "stages", "jobs")
	if !ok || !isPipelineNode(fields["version"], yaml.ScalarNode, "!!int") {
		return nil, errPipeline
	}
	switch fields["version"].Value {
	case "1":
		if len(fields) != 2 {
			return nil, errPipeline
		}
		steps, ok := pipelineSteps(fields["steps"])
		if !ok {
			return nil, errPipeline
		}
		return pipelineBuildCommand([]pipelineJob{{steps: steps}}), nil
	case "2":
		if len(fields) != 3 || fields["steps"] != nil {
			return nil, errPipeline
		}
		plan, err := pipelinePlan(fields["stages"], fields["jobs"])
		if err != nil {
			return nil, err
		}
		return pipelineBuildCommand(plan), nil
	default:
		return nil, errPipeline
	}
}

func pipelineMapping(node *yaml.Node, allowed ...string) (map[string]*yaml.Node, bool) {
	if !isPipelineNode(node, yaml.MappingNode, "!!map") || len(node.Content) > 2*len(allowed) {
		return nil, false
	}
	result := make(map[string]*yaml.Node, len(allowed))
	for i := 0; i < len(node.Content); i += 2 {
		key := node.Content[i]
		if !isPipelineNode(key, yaml.ScalarNode, "!!str") || result[key.Value] != nil {
			return nil, false
		}
		matched := false
		for _, field := range allowed {
			if key.Value == field {
				matched = true
				break
			}
		}
		if !matched {
			return nil, false
		}
		result[key.Value] = node.Content[i+1]
	}
	return result, true
}

func pipelineSteps(node *yaml.Node) ([][]string, bool) {
	if !isPipelineNode(node, yaml.SequenceNode, "!!seq") || len(node.Content) == 0 || len(node.Content) > 16 {
		return nil, false
	}
	steps := make([][]string, 0, len(node.Content))
	for _, step := range node.Content {
		if !isPipelineNode(step, yaml.SequenceNode, "!!seq") || len(step.Content) > 32 {
			return nil, false
		}
		args := make([]string, 0, len(step.Content))
		for _, arg := range step.Content {
			if !isPipelineNode(arg, yaml.ScalarNode, "!!str") {
				return nil, false
			}
			args = append(args, arg.Value)
		}
		if !validBuildCommand(args) {
			return nil, false
		}
		steps = append(steps, args)
	}
	return steps, true
}

func pipelineNames(node *yaml.Node, limit int) ([]string, bool) {
	if !isPipelineNode(node, yaml.SequenceNode, "!!seq") || len(node.Content) > limit {
		return nil, false
	}
	names := make([]string, 0, len(node.Content))
	seen := make(map[string]bool, len(node.Content))
	for _, name := range node.Content {
		if !isPipelineNode(name, yaml.ScalarNode, "!!str") || !pipelineIdentifier.MatchString(name.Value) || seen[name.Value] {
			return nil, false
		}
		seen[name.Value] = true
		names = append(names, name.Value)
	}
	return names, true
}

func pipelinePlan(stagesNode, jobsNode *yaml.Node) ([]pipelineJob, error) {
	stages, ok := pipelineNames(stagesNode, maxPipelineStages)
	if !ok || len(stages) == 0 {
		return nil, errPipelineStages
	}
	stageOrder := make(map[string]int, len(stages))
	for i, stage := range stages {
		stageOrder[stage] = i
	}
	if !isPipelineNode(jobsNode, yaml.SequenceNode, "!!seq") || len(jobsNode.Content) == 0 || len(jobsNode.Content) > maxPipelineJobs {
		return nil, errPipelineJobs
	}
	jobs := make(map[string]pipelineJob, len(jobsNode.Content))
	byStage := make([][]string, len(stages))
	stepCount := 0
	for _, node := range jobsNode.Content {
		fields, ok := pipelineMapping(node, "name", "stage", "needs", "steps")
		if !ok || !isPipelineNode(fields["name"], yaml.ScalarNode, "!!str") || !isPipelineNode(fields["stage"], yaml.ScalarNode, "!!str") {
			return nil, errPipelineJobs
		}
		name, stage := fields["name"].Value, fields["stage"].Value
		index, declared := stageOrder[stage]
		if !declared || !pipelineIdentifier.MatchString(name) || jobs[name].name != "" {
			return nil, errPipelineJobs
		}
		steps, ok := pipelineSteps(fields["steps"])
		stepCount += len(steps)
		if !ok || stepCount > maxPipelineSteps {
			return nil, errPipelineJobs
		}
		var needs []string
		if fields["needs"] != nil {
			needs, ok = pipelineNames(fields["needs"], maxPipelineJobs-1)
			if !ok {
				return nil, errPipelineNeeds
			}
		}
		jobs[name] = pipelineJob{name: name, stage: stage, needs: needs, steps: steps}
		byStage[index] = append(byStage[index], name)
	}

	// Resolve the whole plan before starting a build. Stage barriers always
	// apply, even with explicit needs. Within a stage, the first declared
	// satisfied job wins; this order is deterministic on every runner.
	plan := make([]pipelineJob, 0, len(jobs))
	done := make(map[string]bool, len(jobs))
	for _, names := range byStage {
		if len(names) == 0 {
			return nil, errPipelineStages
		}
		for end := len(plan) + len(names); len(plan) < end; {
			var next pipelineJob
			for _, name := range names {
				if done[name] {
					continue
				}
				candidate := jobs[name]
				ready := true
				for _, dep := range candidate.needs {
					if !done[dep] {
						ready = false
						break
					}
				}
				if ready {
					next = candidate
					break
				}
			}
			if next.name == "" {
				return nil, errPipelineNeeds
			}
			done[next.name] = true
			plan = append(plan, next)
		}
	}
	return plan, nil
}

func pipelineBuildCommand(plan []pipelineJob) []string {
	result := []string{"/bin/sh", "-ec", "", "sourcelab-pipeline"}
	var script strings.Builder
	var stage string
	for _, job := range plan {
		// Only validated identifiers are used in the generated labels.
		if job.stage != stage {
			stage = job.stage
			_, _ = fmt.Fprintf(&script, "printf 'Pipeline stage %s\\n' >&2\n", stage)
		}
		if job.name != "" {
			_, _ = fmt.Fprintf(&script, "printf 'Pipeline job %s\\n' >&2\n", job.name)
		}
		for i, args := range job.steps {
			_, _ = fmt.Fprintf(&script, "printf 'Pipeline step %d/%d\\n' >&2\n", i+1, len(job.steps))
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

func isPipelineNode(n *yaml.Node, kind yaml.Kind, tag string) bool {
	return n != nil && n.Kind == kind && n.Tag == tag && n.Anchor == "" && n.Style&yaml.TaggedStyle == 0
}
