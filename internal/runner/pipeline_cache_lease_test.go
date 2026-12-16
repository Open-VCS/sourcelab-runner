package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/Open-VCS/sourcelab-runner/pipeline"
)

func TestCacheLeaseBindsPinnedJobAndDoesNotRunSerially(t *testing.T) {
	c, _ := fixture(t)
	c.Trigger, c.RepositoryPipeline, c.PipelineCache = sharedJobsTrigger, true, true
	root := t.TempDir()
	data := []byte("version: 3\nstages: [build]\njobs:\n  - {name: Compile, stage: build, cache_key: clang-v1, steps: [[echo, compile]]}\n  - {name: Verify, stage: build, steps: [[echo, verify]]}\n")
	if err := os.WriteFile(filepath.Join(root, pipeline.Filename), data, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	lease := job{PipelineProtocol: pipeline.CacheProtocol, PipelineJob: "Compile", PipelineDigest: hex.EncodeToString(sum[:]), CacheKeyDigest: pipeline.CacheKeyDigest("clang-v1")}
	if !validPipelineAssignment(c, lease) {
		t.Fatal("cache-enabled worker rejected exact job identity")
	}
	commands, err := pipelineCommandForJob(root, lease)
	if err != nil || commands[len(commands)-1] != "compile" {
		t.Fatal("leased cache job was not selected", err)
	}

	noCache := lease
	noCache.PipelineJob, noCache.CacheKeyDigest = "Verify", ""
	if cmd, err := pipelineCommandForJob(root, noCache); err != nil || cmd[len(cmd)-1] != "verify" {
		t.Fatal("ordinary prerequisite of cache graph could not run", err)
	}
	for _, bad := range []job{
		{},
		{PipelineProtocol: pipelineDAGV1, PipelineJob: lease.PipelineJob, PipelineDigest: lease.PipelineDigest},
		{PipelineProtocol: pipeline.CacheProtocol, PipelineJob: lease.PipelineJob, PipelineDigest: lease.PipelineDigest},
		{PipelineProtocol: pipeline.CacheProtocol, PipelineJob: "Verify", PipelineDigest: lease.PipelineDigest, CacheKeyDigest: lease.CacheKeyDigest},
		{PipelineProtocol: pipeline.CacheProtocol, PipelineJob: lease.PipelineJob, PipelineDigest: pipeline.CacheKeyDigest("wrong-plan"), CacheKeyDigest: lease.CacheKeyDigest},
	} {
		if cmd, err := pipelineCommandForJob(root, bad); err == nil || len(cmd) != 0 {
			t.Fatal("cache pipeline could run through a serial, wrong job or unpinned mode")
		}
	}
	mixed := lease
	mixed.PipelineApproval = "3ca8e4a3-956c-44b1-92b0-97703fe007cf"
	for _, protocol := range []string{pipeline.CacheProtocol, pipeline.DAGApprovalProtocol} {
		mixed.PipelineProtocol = protocol
		if validPipelineAssignment(c, mixed) {
			t.Fatalf("accepted mixed lease in %s", protocol)
		}
		if cmd, err := pipelineCommandForJob(root, mixed); err == nil || len(cmd) != 0 {
			t.Fatalf("could select a command for mixed lease in %s", protocol)
		}
	}
	c.PipelineCache = false
	if validPipelineAssignment(c, lease) {
		t.Fatal("runner without cache opt-in accepted cache protocol")
	}
	c.PipelineCache = true
	lease.VariablesVersion = ciVariablesV1
	if validPipelineAssignment(c, lease) {
		t.Fatal("runner accepted cache lease with managed variables")
	}
}
