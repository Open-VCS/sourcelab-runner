//go:build linux

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Open-VCS/sourcelab-runner/internal/kubernetesexecutor"
)

const testUID = "fedcba98-4321-4321-abcd-0123456789ab"

func TestGateStagesThenReleasesExactlyOnce(t *testing.T) {
	checkout, spool, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(checkout, ".sourcelab-ci.yml"), []byte("version: 1\nsteps:\n  - [\"/bin/true\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	stage, err := kubernetesexecutor.StageSource(ctx, checkout, spool, kubernetesexecutor.SourceLimits{ArchiveBytes: 16 << 10, FileBytes: 8 << 10, Entries: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	started := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- runGate(ctx, workspace, testUID, []string{"--wait-for-staged-input"}, nil, nil, func(_ context.Context, p string) error { started <- p; return nil })
	}()
	var out bytes.Buffer
	if err := runGate(ctx, workspace, testUID, []string{"release-v1"}, strings.NewReader(releaseInput), &out, nil); err == nil {
		t.Fatal("released without source")
	}
	out.Reset()
	m := stage.Manifest()
	if err := runGate(ctx, workspace, testUID, []string{"receive-v1", strconv.FormatInt(m.Bytes, 10), m.SHA256}, stage, &out, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), fmt.Sprintf("SOURCELAB-POD-UID %s\nSOURCELAB-STAGED %s\n", testUID, m.SHA256); got != want {
		t.Fatalf("got %q; want %q", got, want)
	}
	select {
	case <-started:
		t.Fatal("build started with no release")
	case <-time.After(45 * time.Millisecond):
	}
	out.Reset()
	if err := runGate(ctx, workspace, testUID, []string{"release-v1"}, strings.NewReader(releaseInput+"junk"), &out, nil); err == nil {
		t.Fatal("released with extra input")
	}
	out.Reset()
	if err := runGate(ctx, workspace, testUID, []string{"release-v1"}, strings.NewReader(releaseInput), &out, nil); err != nil {
		t.Fatal(err)
	}
	if out.String() != "SOURCELAB-POD-UID "+testUID+"\nSOURCELAB-RELEASED\n" {
		t.Fatal("wrong release ACK")
	}
	select {
	case dir := <-started:
		if dir != filepath.Join(workspace, "source") {
			t.Fatalf("wrong staged root: %s", dir)
		}
	case <-ctx.Done():
		t.Fatal("gate did not start")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := runGate(ctx, workspace, testUID, []string{"release-v1"}, strings.NewReader(releaseInput), &out, nil); err == nil {
		t.Fatal("released twice")
	}
}

func TestGateRejectsOtherCommandsAndForgedUID(t *testing.T) {
	for _, tt := range []struct {
		uid string
		cmd []string
	}{
		{uid: testUID, cmd: []string{"/bin/sh", "-c", "true"}},
		{uid: "not-from-downward-api", cmd: []string{"release-v1"}},
		{uid: testUID, cmd: []string{"receive-v1", "001024", strings.Repeat("a", 64)}},
		{uid: testUID, cmd: []string{"--wait-for-staged-input", "extra"}},
	} {
		var out bytes.Buffer
		if err := runGate(t.Context(), t.TempDir(), tt.uid, tt.cmd, strings.NewReader(""), &out, nil); err == nil || out.Len() != 0 {
			t.Fatalf("accepted invalid identity/command: %+v", tt)
		}
	}
}
