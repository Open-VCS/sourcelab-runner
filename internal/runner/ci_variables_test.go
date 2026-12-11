package runner

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCIVariablesRejectInvalidInputWithoutDisclosingValues(t *testing.T) {
	for _, key := range []string{"lower", "5NAME", "ABC-DEF", "NAME=VALUE", "SOURCELAB_TOKEN", "CI_JOB_ID", "LORE_TOKEN", "PATH", "IFS", "LD_PRELOAD", "BASH_ENV", "PS4"} {
		const sentinel = "fixture-value-not-for-errors"
		err := validateCIVariables([]ciVariable{{Key: key, Value: sentinel, Kind: "variable"}})
		if err == nil || strings.Contains(err.Error(), sentinel) {
			t.Fatal("invalid key accepted or error leaked a value")
		}
	}
	for _, inputs := range [][]ciVariable{
		{{Key: "A", Kind: "file"}, {Key: "A", Kind: "variable"}},
		{{Key: "A", Kind: "directory"}},
		{{Key: "A", Kind: "file", Value: "has\x00nul"}},
		{{Key: "A", Kind: "variable", Value: "\xff"}},
		{{Key: "A", Kind: "variable", Value: "short", Mask: true}},
		{{Key: "A", Kind: "variable", Value: strings.Repeat("x", maxCIVariableBytes+1)}},
	} {
		if validateCIVariables(inputs) == nil {
			t.Fatal("invalid variable inputs accepted")
		}
	}
	for _, raw := range []string{
		`{"key":"EMPTY","kind":"variable","mask":false}`,
		`{"key":"EMPTY","value":null,"kind":"variable","mask":false}`,
		`{"key":"EMPTY","value":"","kind":"variable","mask":false,"unexpected":true}`,
	} {
		var v ciVariable
		if json.Unmarshal([]byte(raw), &v) == nil {
			t.Fatal("incomplete protocol variable accepted")
		}
	}
}

func TestMaskedCILogDoesNotWriteUnredactedBytesAcrossFragments(t *testing.T) {
	variables := []ciVariable{
		{Key: "OVERLAP_ONE", Value: "secret-head-tail", Kind: "variable", Mask: true},
		{Key: "OVERLAP_TWO", Value: "tail-and-rest", Kind: "variable", Mask: true},
		{Key: "MULTI", Value: "fragment-one\r\nfragment-two\n", Kind: "file", Mask: true},
		{Key: "VISIBLE", Value: "visible-value", Kind: "variable"},
	}
	const raw = "before secret-head-tail-and-rest after fragment-two / fragment-one and visible-value"
	const want = "before [MASKED] after [MASKED] / [MASKED] and visible-value"
	for split := range len(raw) + 1 {
		var output bytes.Buffer
		log := newMaskedLog(&output, variables)
		for _, part := range []string{raw[:split], raw[split:]} {
			if _, err := io.WriteString(log, part); err != nil {
				t.Fatal(err)
			}
		}
		if err := log.Close(); err != nil || output.String() != want {
			t.Fatalf("fragment boundary %d did not redact exactly", split)
		}
	}
	// Ensure retention of potential prefixes before handing a single byte
	// to persistent storage, even when the underlying log has a short limit.
	var output bytes.Buffer
	log := newMaskedLog(&boundedLog{w: &output, n: 8}, variables)
	for i := range len("secret-head-tail") {
		if _, err := io.WriteString(log, "secret-head-tail"[i:i+1]); err != nil || strings.Contains(output.String(), "secret") {
			t.Fatal("secret prefix reached the persistent log")
		}
	}
	if err := log.Close(); err != nil || !strings.HasPrefix(output.String(), "[MASKED]") {
		t.Fatal("missing bounded-log redaction")
	}
}

func TestDockerVariableBootstrapPreservesLiteralValuesAndPrivateFiles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Docker shared CI variables require Linux")
	}
	const tricky = "literal \" ' $HOME $(touch escaped) ; `no-eval`\n\n"
	const file = "private line one\r\nprivate line two\n\n"
	variables := []ciVariable{
		{Key: "FIXTURE_VAR", Value: tricky, Kind: "variable", Mask: true},
		{Key: "FIXTURE_FILE", Value: file, Kind: "file", Mask: true},
		{Key: "FIXTURE_EMPTY", Kind: "variable"},
	}
	if err := validateCIVariables(variables); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	// Change only the host test's tmp path: production uses the container's
	// own ephemeral tmpfs and cannot create a plaintext file on the host.
	script := strings.ReplaceAll(dockerVariableBootstrap, "/tmp/.sourcelab-vars.", filepath.Join(root, ".sourcelab-vars."))
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-ec", script+`
		test -z "$FIXTURE_EMPTY" && test "${FIXTURE_EMPTY+x}" = x
		test "$(stat -c %a "$FIXTURE_FILE")" = 600
		test "$(stat -c %a "$(dirname "$FIXTURE_FILE")")" = 700
		test ! -e escaped
		if read -r leaked; then exit 1; fi
		printf %s "$FIXTURE_VAR" > actual-variable
		cat "$FIXTURE_FILE" > actual-file
	`)
	cmd.Dir, cmd.Env, cmd.Stdin = root, []string{"PATH=/usr/bin:/bin"}, encodeCIVariables(variables)
	if err := cmd.Run(); err != nil {
		t.Fatalf("private bootstrap failed: %v", err)
	}
	for name, want := range map[string]string{"actual-variable": tricky, "actual-file": file} {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(b) != want {
			t.Fatal("bootstrap changed literal value")
		}
	}
	c := Config{jobVariables: variables}
	args := strings.Join(dockerBuildArgs(c, "/host/checkout", "job"), " ")
	if !strings.Contains(args, "--interactive") || strings.Contains(args, tricky) || strings.Contains(args, file) || strings.Contains(args, "FIXTURE_VAR") {
		t.Fatal("Docker launch arguments expose/omit private stdin transport")
	}
}

func TestDockerVariableProbeMountsOnlyReadableSyntheticChild(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Docker shared CI variables require Linux")
	}
	dir := t.TempDir()
	cli := filepath.Join(dir, "probe-fixture-docker")
	// The previous probe mounted its 0700 workspace directly. Assert the
	// source bind has the same permissions as a real normalized checkout
	// while its private parent is still not the bound source.
	const script = `#!/bin/sh
set -eu
shift 4
if [ "$1" = rm ]; then exit 0; fi
test "$1" = run
for arg do
  case "$arg" in
    --mount=type=bind,src=*,dst=/source,readonly,bind-recursive=disabled)
      source=${arg#--mount=type=bind,src=}
      source=${source%,dst=/source,readonly,bind-recursive=disabled}
      test "${source##*/}" = source
      test "$(stat -c %a "$source")" = 755
      test "$(stat -c %a "$(dirname "$source")")" = 700
      test "$(cat | wc -l)" = 7
      printf %s TEST_COMPLETED > "$(dirname "$(dirname "$source")")/probe-observed"
      exit 0
      ;;
  esac
done
exit 1
`
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{StateDirectory: dir, DockerBinary: cli}
	if err := checkDockerVariables(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "probe-observed")); err != nil || string(raw) != "TEST_COMPLETED" {
		t.Fatal("synthetic probe never exercised expected mount")
	}
	if matches, err := filepath.Glob(filepath.Join(dir, "variable-probe-*")); err != nil || len(matches) != 0 {
		t.Fatal("synthetic probe left its workspace behind")
	}
}
