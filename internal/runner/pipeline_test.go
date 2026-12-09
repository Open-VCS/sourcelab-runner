package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPinnedPipelineKeepsArgumentsLiteralAndStopsOnFailure(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, pipelineName)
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
	link := filepath.Join(dir, pipelineName)
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	if _, err := repositoryPipelineCommand(dir); err == nil {
		t.Fatal("accepted a symlink")
	}
}
