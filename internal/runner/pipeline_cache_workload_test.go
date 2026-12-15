package runner

import (
	"strings"
	"testing"
)

func TestPipelineCacheWorkloadDoesNotMountWritableHostState(t *testing.T) {
	c, _ := fixture(t)
	c.ArtifactMiB = 0
	baseline := strings.Join(dockerBuildArgs(c, "/tmp/job/source", "runner-job"), "\n")
	if strings.Contains(baseline, "/cache") {
		t.Fatal("ordinary run unexpectedly requests cache storage")
	}
	c.jobCache = &pipelineCacheWorkload{input: "/tmp/job/read-only-cache"}
	got := strings.Join(dockerBuildArgs(c, "/tmp/job/source", "runner-job"), "\n")
	for _, want := range []string{
		"--network=none", "--read-only", "--cap-drop=ALL", "--user=65532:65532",
		"src=/tmp/job/source,dst=/source,readonly,bind-recursive=disabled",
		"src=/tmp/job/read-only-cache,dst=/cache-seed,readonly,bind-recursive=disabled",
		"--tmpfs=/cache:rw,noexec,nosuid,nodev,size=4m",
		"--env=SOURCELAB_CACHE_DIR=/cache",
		"cp -R /cache-seed/. /cache",
		`"$@" >&2`,
		"tar -C /cache -cf - .",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing configured cache isolation %q", want)
		}
	}
	if strings.Count(got, "--mount=") != 2 || strings.Contains(got, "--interactive") {
		t.Fatal("cache added an unexpected mount or standard input")
	}

	c.jobCache.input = ""
	got = strings.Join(dockerBuildArgs(c, "/tmp/job/source", "runner-job"), "\n")
	if strings.Contains(got, "/cache-seed") || strings.Count(got, "--mount=") != 1 {
		t.Fatal("cache miss mounted a nonexistent import directory")
	}
}
