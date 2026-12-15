// Package pipeline validates SourceLab repository pipeline definitions and
// returns a plan without checking out repositories or executing commands.
package pipeline

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Filename is the repository-root file used for a pinned pipeline.
const Filename = ".sourcelab-ci.yml"

// MaxBytes bounds an entire pipeline definition before YAML parsing.
const MaxBytes = 32 << 10

// Cache-enabled plans are never dispatched as legacy serial or ordinary DAGs.
const (
	CachePlanVersion = 3
	CacheProtocol    = "dag-cache-v1"
	CacheClaimHeader = "SourceLab-Pipeline-Cache"
	CacheImageHeader = "SourceLab-Cache-Image"
)

// CacheKeyDigest binds an optional job cache key to an immutable assignment.
func CacheKeyDigest(key string) string {
	if key == "" {
		return ""
	}
	hash := sha256.Sum256([]byte(key))
	return hex.EncodeToString(hash[:])
}

// Plan is a validated pipeline with jobs in deterministic topological order.
// In version 1 Jobs holds a single job with no name, stage or dependencies.
// In version 2 all jobs of a stage must finish before any later stage starts.
type Plan struct {
	Version int
	Jobs    []Job
}

// Job holds one job's explicit dependencies and literal command argument vectors.
type Job struct {
	CacheKey         string
	RequiresApproval bool
	Name             string
	Stage            string
	Needs            []string
	Steps            [][]string
}

func (p Plan) RequiresApproval() bool {
	for _, job := range p.Jobs {
		if job.RequiresApproval {
			return true
		}
	}
	return false
}

// ValidCommand reports whether argv is a nonempty bounded literal command.
func ValidCommand(args []string) bool {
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

const (
	maxPipelineStages = 8
	maxPipelineJobs   = 16
	maxPipelineSteps  = 32
)

var (
	cacheKey           = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	pipelineIdentifier = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,31}$`)
	errPipeline        = errors.New("invalid pipeline: expected one YAML document with version 1 steps or named stages and jobs (versions 2 and 3); unknown, duplicate, and unsupported fields are not accepted")
	errPipelineStages  = errors.New("invalid pipeline: expected 1–8 distinct stages, each with at least one job")
	errPipelineJobs    = errors.New("invalid pipeline: expected 1–16 named jobs in declared stages, each with 1–16 literal steps (32 total)")
	errPipelineNeeds   = errors.New("invalid pipeline: job dependencies must be distinct jobs in the same or an earlier stage, without cycles")
)

// Parse validates one bounded version 1, 2 or 3 YAML document without I/O or
// execution. It preserves literal arguments and rejects unschedulable plans.
// Within each stage, jobs are ordered deterministically by declaration and need.
func Parse(raw []byte) (Plan, error) {
	if len(raw) > MaxBytes {
		return Plan{}, errPipeline
	}
	d := yaml.NewDecoder(bytes.NewReader(raw))
	var root, extra yaml.Node
	if d.Decode(&root) != nil || len(root.Content) != 1 || !errors.Is(d.Decode(&extra), io.EOF) {
		return Plan{}, errPipeline
	}
	fields, ok := pipelineMapping(root.Content[0], "version", "steps", "stages", "jobs")
	if !ok || !isPipelineNode(fields["version"], yaml.ScalarNode, "!!int") {
		return Plan{}, errPipeline
	}
	switch fields["version"].Value {
	case "1":
		if len(fields) != 2 {
			return Plan{}, errPipeline
		}
		steps, ok := pipelineSteps(fields["steps"])
		if !ok {
			return Plan{}, errPipeline
		}
		return Plan{Version: 1, Jobs: []Job{{Steps: steps}}}, nil
	case "2", "3":
		if len(fields) != 3 || fields["steps"] != nil {
			return Plan{}, errPipeline
		}
		cacheEnabled := fields["version"].Value == "3"
		plan, err := pipelinePlan(fields["stages"], fields["jobs"], cacheEnabled)
		if err != nil {
			return Plan{}, err
		}
		if cacheEnabled {
			for _, job := range plan {
				if job.CacheKey != "" {
					return Plan{Version: CachePlanVersion, Jobs: plan}, nil
				}
			}
			return Plan{}, errors.New("version 3 requires at least one named job with a cache key")
		}
		return Plan{Version: 2, Jobs: plan}, nil
	default:
		return Plan{}, errPipeline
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
		if !ValidCommand(args) {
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

func pipelinePlan(stagesNode, jobsNode *yaml.Node, cacheEnabled bool) ([]Job, error) {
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
	jobs := make(map[string]Job, len(jobsNode.Content))
	byStage := make([][]string, len(stages))
	stepCount := 0
	allowed := []string{"name", "stage", "needs", "steps"}
	if cacheEnabled {
		allowed = append(allowed, "cache_key")
	} else {
		allowed = append(allowed, "requires_approval")
	}
	for _, node := range jobsNode.Content {
		fields, ok := pipelineMapping(node, allowed...)
		if !ok || !isPipelineNode(fields["name"], yaml.ScalarNode, "!!str") || !isPipelineNode(fields["stage"], yaml.ScalarNode, "!!str") {
			return nil, errPipelineJobs
		}
		name, stage := fields["name"].Value, fields["stage"].Value
		index, declared := stageOrder[stage]
		if !declared || !pipelineIdentifier.MatchString(name) || jobs[name].Name != "" {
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
		approval := fields["requires_approval"]
		if approval != nil && (!isPipelineNode(approval, yaml.ScalarNode, "!!bool") || approval.Value != "true") {
			return nil, errPipelineJobs
		}
		key := ""
		if cache := fields["cache_key"]; cache != nil {
			if !isPipelineNode(cache, yaml.ScalarNode, "!!str") || !cacheKey.MatchString(cache.Value) {
				return nil, errors.New("cache key must be a literal 1–64 character identifier")
			}
			key = cache.Value
		}
		jobs[name] = Job{Name: name, Stage: stage, Needs: needs, Steps: steps, CacheKey: key, RequiresApproval: approval != nil}
		byStage[index] = append(byStage[index], name)
	}

	// Resolve the whole plan before starting a build. Stage barriers always
	// apply, even with explicit needs. Within a stage, the first declared
	// satisfied job wins; this order is deterministic on every runner.
	plan := make([]Job, 0, len(jobs))
	done := make(map[string]bool, len(jobs))
	for _, names := range byStage {
		if len(names) == 0 {
			return nil, errPipelineStages
		}
		for end := len(plan) + len(names); len(plan) < end; {
			var next Job
			for _, name := range names {
				if done[name] {
					continue
				}
				candidate := jobs[name]
				ready := true
				for _, dep := range candidate.Needs {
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
			if next.Name == "" {
				return nil, errPipelineNeeds
			}
			done[next.Name] = true
			plan = append(plan, next)
		}
	}
	return plan, nil
}

func isPipelineNode(n *yaml.Node, kind yaml.Kind, tag string) bool {
	return n != nil && n.Kind == kind && n.Tag == tag && n.Anchor == "" && n.Style&yaml.TaggedStyle == 0
}
