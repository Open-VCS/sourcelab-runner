package runner

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

type inertDedicatedNative struct{}

func (inertDedicatedNative) start(context.Context, Config) error { return nil }

func (inertDedicatedNative) build(context.Context, Config, job, string, io.Writer) error {
	panic("assignment validation must not execute a job")
}
func (inertDedicatedNative) recoverInterrupted(Config, job) error { return nil }

func TestWindowsDedicatedJobAcceptsOnlyKnownOptionalOutputAndKeepsItLocal(t *testing.T) {
	config := Config{RepositoryID: "repo", LoreRepositoryID: "native"}
	j := job{RepositoryID: "repo", NativeID: "native", OutputCapability: managedOutputCapability}
	if !dedicatedWindowsJob(config, j) {
		t.Fatal("legacy opt-in output advertisement rejected an otherwise valid dedicated job")
	}
	windows := &service{c: config, native: inertDedicatedNative{}}
	if windows.serverJobOutputsEnabled(j) {
		t.Fatal("dedicated Windows job was allowed to publish managed output")
	}
	legacy := &service{c: config}
	if !legacy.serverJobOutputsEnabled(j) {
		t.Fatal("legacy output handling changed outside the dedicated Windows worker")
	}
	for _, change := range []func(*job){
		func(j *job) { j.OutputCapability = dagOutputCapability },
		func(j *job) { j.OutputCapability = "unsupported-v9" },
		func(j *job) { j.RepositoryID = "different" },
		func(j *job) { j.NativeID = "different" },
		func(j *job) { j.PipelineProtocol = pipelineDAGV1 },
		func(j *job) { j.VariablesVersion = ciVariablesV1 },
		func(j *job) { j.CacheKeyDigest = "assigned-cache" },
	} {
		invalid := j
		change(&invalid)
		if dedicatedWindowsJob(config, invalid) {
			t.Fatal("dedicated Windows worker accepted an unsupported job")
		}
	}
}

func TestWindowsDedicatedScratchIsShortAndLeaseSpecific(t *testing.T) {
	s := &service{native: inertDedicatedNative{}, q: &queue{dir: t.TempDir()}}
	j := job{Branch: strings.Repeat("a", 32), Revision: strings.Repeat("b", 64), Lease: "b2c170ab-be06-471d-94d5-19cef4019051"}
	old := s.supervisorScratch(j)
	if filepath.Dir(old) != s.q.dir || len(filepath.Base(old)) >= len(j.key()) {
		t.Fatalf("invalid private scratch path: %s", old)
	}
	j.Lease = "51d08f8f-7051-42e5-b620-2aa1226def72"
	if s.supervisorScratch(j) == old {
		t.Fatal("second lease shares the same checkout")
	}
	if got := loreLoginFailure("private-marker ERROR: filename too long").Error(); got != "stock Lore login failed: native path too long" {
		t.Fatalf("unexpected diagnosis: %s", got)
	}
}
