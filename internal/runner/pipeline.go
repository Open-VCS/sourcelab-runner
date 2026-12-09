package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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

func decodePipeline(raw []byte) ([]string, error) {
	d := yaml.NewDecoder(bytes.NewReader(raw))
	var root, extra yaml.Node
	invalid := errors.New("invalid pipeline: expected one YAML document with version: 1 and 1–16 nonempty literal steps")
	if d.Decode(&root) != nil || len(root.Content) != 1 || !errors.Is(d.Decode(&extra), io.EOF) {
		return nil, invalid
	}
	fields := root.Content[0]
	if !isPipelineNode(fields, yaml.MappingNode, "!!map") || len(fields.Content) != 4 {
		return nil, invalid
	}
	var version, steps *yaml.Node
	for i := 0; i < len(fields.Content); i += 2 {
		key, value := fields.Content[i], fields.Content[i+1]
		if !isPipelineNode(key, yaml.ScalarNode, "!!str") {
			return nil, invalid
		}
		switch {
		case key.Value == "version" && version == nil:
			version = value
		case key.Value == "steps" && steps == nil:
			steps = value
		default:
			return nil, invalid
		}
	}
	if !isPipelineNode(version, yaml.ScalarNode, "!!int") || version.Value != "1" ||
		!isPipelineNode(steps, yaml.SequenceNode, "!!seq") || len(steps.Content) == 0 || len(steps.Content) > 16 {
		return nil, invalid
	}
	result := []string{"/bin/sh", "-ec", "", "sourcelab-pipeline"}
	var script strings.Builder
	for i, step := range steps.Content {
		if !isPipelineNode(step, yaml.SequenceNode, "!!seq") {
			return nil, invalid
		}
		var args []string
		for _, arg := range step.Content {
			if !isPipelineNode(arg, yaml.ScalarNode, "!!str") {
				return nil, invalid
			}
			args = append(args, arg.Value)
		}
		if !validBuildCommand(args) {
			return nil, invalid
		}
		_, _ = fmt.Fprintf(&script, "printf 'Pipeline step %d/%d\\n' >&2\n", i+1, len(steps.Content))
		_, _ = fmt.Fprintf(&script, "(\"${1}\"")
		for j := 2; j <= len(args); j++ {
			_, _ = fmt.Fprintf(&script, " \"${%d}\"", j)
		}
		_, _ = fmt.Fprintf(&script, ")\nshift %d\n", len(args))
		result = append(result, args...)
	}
	result[2] = script.String()
	return result, nil
}

func isPipelineNode(n *yaml.Node, kind yaml.Kind, tag string) bool {
	return n != nil && n.Kind == kind && n.Tag == tag && n.Anchor == "" && n.Style&yaml.TaggedStyle == 0
}
