package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

const windowsPipelineProtocol = "windows-dedicated-v1"
const windowsPipelineHeader = "X-SourceLab-Windows-Pipeline"
const windowsOutputHeader = "X-SourceLab-Windows-Output"
const windowsOutputProtocol = "windows-attachments-v1"

func (c Config) windowsOutputs() bool {
	return c.windowsPipeline() && (c.PublishLogs || c.PublishArtifacts)
}
func (c Config) windowsOutputCapability() string {
	if c.windowsOutputs() {
		return windowsOutputProtocol
	}
	return ""
}

var windowsActionID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func (c Config) windowsPipeline() bool {
	return c.nativeWindowsExecutor() && c.Trigger == serverJobsTrigger && c.RepositoryPipeline
}
func validateWindowsActions(c Config) error {
	valid := func(cmd []string) bool {
		return pipeline.ValidCommand(cmd) && cleanConfigPath(cmd[0]) && strings.EqualFold(filepath.Ext(cmd[0]), ".exe") &&
			!pathsOverlapFold(c.Windows.WorkDirectory, cmd[0])
	}
	if !c.RepositoryPipeline {
		if len(c.Windows.Actions) != 0 || !valid(c.Command) {
			return errors.New("Windows fixed command requires an absolute operator-managed executable and no action map")
		}
		return nil
	}
	if len(c.Command) != 0 || len(c.Windows.Actions) == 0 || len(c.Windows.Actions) > 32 {
		return errors.New("Windows pipeline requires 1–32 operator-defined actions and no fixed command")
	}
	for id, cmd := range c.Windows.Actions {
		if !windowsActionID.MatchString(id) || !valid(cmd) {
			return errors.New("invalid Windows action name or absolute operator command")
		}
	}
	return nil
}

// Read and validate the entire plan in the supervisor's verified checkout
// before any action runs or a copy is exposed to the worker identity.
func resolveWindowsWorkload(c Config, j job, checkout string) ([][]string, error) {
	if !dedicatedWindowsJob(c, j) {
		return nil, errors.New("invalid dedicated Windows assignment")
	}
	if !c.windowsPipeline() {
		return [][]string{c.Command}, nil
	}
	plan, err := readPinnedPipeline(checkout, j.PipelineDigest)
	if err != nil {
		return nil, err
	}
	if plan.Version != 1 || len(plan.Jobs) != 1 {
		return nil, errors.New("Windows dedicated actions require a version 1 serial pipeline")
	}
	commands := make([][]string, 0, len(plan.Jobs[0].Steps))
	for _, step := range plan.Jobs[0].Steps {
		if len(step) != 1 || !windowsActionID.MatchString(step[0]) {
			return nil, errors.New("Windows pipeline steps require one lowercase action identifier and no arguments")
		}
		argv, ok := c.Windows.Actions[step[0]]
		if !ok {
			return nil, errors.New("Windows pipeline action is not configured on this worker")
		}
		commands = append(commands, argv)
	}
	return commands, nil
}

// One checkout and overall deadline per lease. Never start later actions
// after a previous failure, cleanup error or cancellation.
func runWindowsCommands(ctx context.Context, commands [][]string, out io.Writer, run func([]string) error) error {
	for i, cmd := range commands {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(commands) > 1 {
			if _, err := fmt.Fprintf(out, "Windows action %d/%d\n", i+1, len(commands)); err != nil {
				return err
			}
		}
		if err := run(cmd); err != nil {
			return err
		}
	}
	return ctx.Err()
}
