//go:build linux

// sourcelab-job-gate is the sole entrypoint for an operator-pinned sandbox
// image. Its remotecommand helpers are fixed, not a generic remote shell.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Open-VCS/sourcelab-runner/internal/kubernetesexecutor"
	"github.com/Open-VCS/sourcelab-runner/internal/runner"
)

const (
	work         = "/work"
	source       = "/work/source"
	released     = ".sourcelab-start"
	releaseInput = "SOURCE-LAB-RELEASE-V1\n"
)

func main() {
	if os.Getuid() != 65532 || os.Getgid() != 65532 {
		fmt.Fprintln(os.Stderr, "SourceLab gate requires the isolated workload identity")
		os.Exit(125)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := runGate(ctx, work, os.Getenv("SOURCELAB_POD_UID"), os.Args[1:], os.Stdin, os.Stdout, execPipeline); err != nil {
		// Do not expose source paths, contents, argv, or env through gate errors.
		fmt.Fprintln(os.Stderr, "SourceLab gate refused or could not start the workload")
		os.Exit(125)
	}
}

func runGate(ctx context.Context, workspace, uid string, args []string, in io.Reader, out io.Writer, start func(context.Context, string) error) error {
	if !kubernetesexecutor.ValidPodUID(uid) || len(args) < 1 {
		return errors.New("invalid workload gate identity")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch args[0] {
	case "--wait-for-staged-input":
		if len(args) != 1 {
			return errors.New("invalid primary gate arguments")
		}
		return waitForRelease(ctx, workspace, start)
	case "receive-v1":
		if len(args) != 3 {
			return errors.New("invalid source receiver arguments")
		}
		length, err := strconv.ParseInt(args[1], 10, 64)
		if err != nil || length < 1024 || length > 64<<30 || strconv.FormatInt(length, 10) != args[1] {
			return errors.New("invalid source length")
		}
		if _, err := fmt.Fprintf(out, "SOURCELAB-POD-UID %s\n", uid); err != nil {
			return err
		}
		manifest := kubernetesexecutor.SourceManifest{Bytes: length, SHA256: args[2]}
		// The named /work tmpfs is the independent, audited hard workspace cap.
		// The controller applies its lower operator-defined file/entry budgets.
		limits := kubernetesexecutor.SourceLimits{ArchiveBytes: length, FileBytes: length - 1024, Entries: 1_000_000}
		if err := kubernetesexecutor.ReceiveSource(ctx, workspace, in, manifest, limits); err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "SOURCELAB-STAGED %s\n", manifest.SHA256)
		return err
	case "release-v1":
		if len(args) != 1 {
			return errors.New("invalid release helper arguments")
		}
		if _, err := fmt.Fprintf(out, "SOURCELAB-POD-UID %s\n", uid); err != nil {
			return err
		}
		token, err := io.ReadAll(io.LimitReader(in, int64(len(releaseInput)+1)))
		if err != nil || string(token) != releaseInput {
			return errors.New("invalid workload release input")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		root, err := os.OpenRoot(workspace)
		if err != nil {
			return err
		}
		defer root.Close()
		info, err := root.Lstat("source")
		if err != nil || !info.IsDir() {
			return errors.New("verified staged source unavailable")
		}
		// Mkdir publishes a complete marker atomically and rejects repeat release.
		if err := root.Mkdir(released, 0700); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "SOURCELAB-RELEASED")
		return err
	default:
		return errors.New("unsupported workload helper")
	}
}

func waitForRelease(ctx context.Context, workspace string, start func(context.Context, string) error) error {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	timer := time.NewTicker(30 * time.Millisecond)
	defer timer.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := root.Lstat(released)
		if err == nil {
			if !info.IsDir() {
				return errors.New("invalid workload release marker")
			}
			return start(ctx, root.Name()+"/source")
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func execPipeline(ctx context.Context, checkout string) error {
	if checkout != source {
		return errors.New("invalid workload directory")
	}
	argv, err := runner.StagedKubernetesPipeline(checkout)
	if err != nil {
		return err
	}
	if len(argv) < 1 || argv[0] != "/bin/sh" {
		return errors.New("invalid workload command")
	}
	if err := os.Chdir(checkout); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Explicit allowlist; neither the UID handshake environment nor ambient
	// image/service variables are part of the repository command's environment.
	return syscall.Exec(argv[0], argv, []string{"HOME=/tmp", "TMPDIR=/tmp", "PATH=/usr/bin:/bin"})
}
