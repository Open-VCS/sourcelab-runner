package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

func TestPinnedPipelineKeepsArgumentsLiteralAndStopsOnFailure(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, pipeline.Filename)
	data := "version: 1\nsteps:\n  - [printf, '%s\\n', 'x; echo injected', '$(echo unwanted)']\n  - ['false']\n  - [echo, unexpected]\n"
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	argv, err := repositoryPipelineCommand(dir)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err == nil || string(out) != "Pipeline step 1/3\nx; echo injected\n$(echo unwanted)\nPipeline step 2/3\n" {
		t.Fatalf("exit=%v, output=%q", err, out)
	}
}

func TestPipelineRejectsUnsupportedYaml(t *testing.T) {
	for _, doc := range []string{
		"version: 2\nsteps: [[true]]",
		"version: 1\nsteps: [[true]]\nimage: alpine",
		"version: 1\nsteps: [[true]]\n---\nnull",
		"version: 1\nsteps: [&cmd [true], *cmd]",
		"version: 1\nsteps: [[echo, 123]]",
		"version: 1\nsteps: [[!!str echo]]",
		"version: 1\nsteps: []",
		"version: 1\nsteps: [['']]",
		"version: 1\nversion: 1",
		"version: 1\nsteps: [[echo, '" + strings.Repeat("x", 4097) + "']]",
	} {
		if _, err := decodePipeline([]byte(doc)); err == nil {
			t.Fatalf("accepted invalid YAML prefix %.70q", doc)
		}
	}
	dir := t.TempDir()
	link := filepath.Join(dir, pipeline.Filename)
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	if _, err := repositoryPipelineCommand(dir); err == nil {
		t.Fatal("accepted a symlink")
	}
}

func TestPipelineV2RunsPinnedJobsInDependencyAndStageOrder(t *testing.T) {
	dir := t.TempDir()
	data := `version: 2
stages: [verify, package]
jobs:
  - name: archive
    stage: package
    needs: [unit]
    steps: [[cat, result.txt]]
  - name: unit
    stage: verify
    needs: [lint]
    steps: [[sh, -ec, 'test "$(cat result.txt)" = "$1"', sh, '$(echo unwanted); literal']]
  - name: lint
    stage: verify
    steps: [[sh, -ec, 'printf "%s\\n" "$1" > result.txt', sh, '$(echo unwanted); literal']]
  - name: smoke
    stage: verify
    steps: [[echo, smoke]]
`
	if err := os.WriteFile(filepath.Join(dir, pipeline.Filename), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	argv, err := repositoryPipelineCommand(dir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	const want = "Pipeline stage verify\nPipeline job lint\nPipeline step 1/1\nPipeline job unit\nPipeline step 1/1\nPipeline job smoke\nPipeline step 1/1\nsmoke\nPipeline stage package\nPipeline job archive\nPipeline step 1/1\n$(echo unwanted); literal\n"
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != want {
		t.Fatalf("exit=%v; want %q, got %q", err, want, out)
	}
}

func TestPipelineV2FailsBeforeStartingLaterJobs(t *testing.T) {
	argv, err := decodePipeline([]byte(`version: 2
stages: [verify, package]
jobs:
  - {name: lint, stage: verify, steps: [['false'], [echo, wrong-step]]}
  - {name: unit, stage: verify, needs: [lint], steps: [[echo, wrong-job]]}
  - {name: pack, stage: package, steps: [[echo, wrong-stage]]}
`))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	if err == nil || string(out) != "Pipeline stage verify\nPipeline job lint\nPipeline step 1/2\n" {
		t.Fatalf("exit=%v, output=%q", err, out)
	}
}

func TestPipelineV2RejectsUnsafeOrUnschedulablePlans(t *testing.T) {
	const prefix = "version: 2\nstages: [verify, package]\njobs:\n"
	const lint = "  - {name: lint, stage: verify, steps: [['true']]}\n"
	const pack = "  - {name: pack, stage: package, steps: [['true']]}\n"
	cases := map[string]string{
		"unknown dependency": prefix + pack + strings.Replace(lint, "steps:", "needs: [unknown], steps:", 1),
		"forward dependency": prefix + pack + strings.Replace(lint, "steps:", "needs: [pack], steps:", 1),
		"self reference":     prefix + pack + strings.Replace(lint, "steps:", "needs: [lint], steps:", 1),
		"dependency cycle": prefix + pack + strings.Replace(lint, "steps:", "needs: [unit], steps:", 1) +
			"  - {name: unit, stage: verify, needs: [lint], steps: [['true']]}\n",
		"duplicate dependency": prefix + lint + strings.Replace(pack, "steps:", "needs: [lint, lint], steps:", 1),
		"duplicate job":        prefix + lint + strings.Replace(pack, "pack,", "lint,", 1),
		"unknown stage":        prefix + lint + strings.Replace(pack, "stage: package", "stage: invalid", 1),
		"duplicate stage":      strings.Replace(prefix, "verify, package", "verify, verify", 1) + lint + pack,
		"empty stage":          prefix + lint,
		"unsafe label":         prefix + lint + strings.Replace(pack, "pack,", "'pack; touch injected',", 1),
		"unknown field":        prefix + lint + strings.Replace(pack, "steps:", "image: alpine, steps:", 1),
		"duplicate field":      prefix + lint + strings.Replace(pack, "steps:", "name: other, steps:", 1),
		"alias":                prefix + "  - &job {name: lint, stage: verify, steps: [['true']]}\n  - *job\n",
		"tag":                  prefix + lint + strings.Replace(pack, "name: pack", "name: !!str pack", 1),
		"merge key":            prefix + lint + strings.Replace(pack, "steps:", "<<: {image: unsafe}, steps:", 1),
		"oversized":            prefix + lint + pack + strings.Repeat(" ", pipeline.MaxBytes),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if argv, err := decodePipeline([]byte(doc)); err == nil || argv != nil {
				t.Fatalf("unsafe pipeline accepted: %v, %v", argv, err)
			}
		})
	}
}
