package pipeline_test

import (
	"reflect"
	"testing"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

func TestParseReturnsLiteralLegacyPlan(t *testing.T) {
	result, err := pipeline.Parse([]byte("version: 1\nsteps:\n  - [printf, '$(name) $HOME', '']\n"))
	want := pipeline.Plan{Version: 1, Jobs: []pipeline.Job{{Steps: [][]string{{"printf", "$(name) $HOME", ""}}}}}
	if err != nil || !reflect.DeepEqual(result, want) {
		t.Fatalf("legacy plan = %#v (%v)", result, err)
	}
}

func TestParseExposesOrderedStagesAndDependencies(t *testing.T) {
	result, err := pipeline.Parse([]byte(`version: 2
stages: [build, test]
jobs:
  - {name: package, stage: build, needs: [compile], steps: [[pack, app]]}
  - {name: lint, stage: build, steps: [[lint]]}
  - {name: run, stage: test, needs: [package], steps: [[test, app]]}
  - {name: compile, stage: build, steps: [[build, app]]}
`))
	want := pipeline.Plan{Version: 2, Jobs: []pipeline.Job{
		{Name: "lint", Stage: "build", Steps: [][]string{{"lint"}}},
		{Name: "compile", Stage: "build", Steps: [][]string{{"build", "app"}}},
		{Name: "package", Stage: "build", Needs: []string{"compile"}, Steps: [][]string{{"pack", "app"}}},
		{Name: "run", Stage: "test", Needs: []string{"package"}, Steps: [][]string{{"test", "app"}}},
	}}
	if err != nil || !reflect.DeepEqual(result, want) {
		t.Fatalf("stage plan = %#v (%v)", result, err)
	}
}

func TestParseDoesNotExposePartialInvalidPlan(t *testing.T) {
	result, err := pipeline.Parse([]byte(`version: 2
stages: [build, test]
jobs:
  - {name: compile, stage: build, steps: [[build]]}
  - {name: first, stage: test, needs: [second], steps: [[test]]}
  - {name: second, stage: test, needs: [first], steps: [[test]]}
`))
	if err == nil || result.Version != 0 || result.Jobs != nil {
		t.Fatalf("invalid definition returned a usable plan %#v (%v)", result, err)
	}
}

func TestCacheAndDeploymentApprovalRequireSeparatePlanVersions(t *testing.T) {
	for _, raw := range []string{
		"version: 2\nstages: [deploy]\njobs: [{name: Ship, stage: deploy, requires_approval: true, cache_key: build, steps: [[echo, ready]]}]\n",
		"version: 3\nstages: [deploy]\njobs: [{name: Ship, stage: deploy, requires_approval: true, cache_key: build, steps: [[echo, ready]]}]\n",
	} {
		if _, err := pipeline.Parse([]byte(raw)); err == nil {
			t.Fatal("pipeline version accepted both cache and deployment approval")
		}
	}
}
