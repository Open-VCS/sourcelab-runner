package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsProcessHelper(t *testing.T) {
	i := 0
	for i < len(os.Args) && os.Args[i] != "--" {
		i++
	}
	if i == len(os.Args) {
		return
	}
	args := os.Args[i+1:]
	switch args[0] {
	case "echo":
		fmt.Fprintln(os.Stdout, args[1])
		os.Exit(0)
	case "fail":
		os.Exit(7)
	case "tree":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		c := exec.Command(exe, "-test.run=^TestWindowsProcessHelper$", "--", "wait")
		if c.Start() != nil {
			os.Exit(3)
		}
		if os.WriteFile(args[1], []byte(strconv.Itoa(c.Process.Pid)), 0600) != nil {
			os.Exit(4)
		}
		if c.Wait() != nil {
			os.Exit(5)
		}
		os.Exit(0)
	case "wait":
		time.Sleep(time.Minute)
		os.Exit(0)
	default:
		os.Exit(6)
	}
}

func TestWindowsNativeProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	output, err := os.Create(filepath.Join(dir, "combined output.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	systemRoot := os.Getenv("SystemRoot")
	if systemRoot == "" {
		t.Fatal("Windows SystemRoot missing")
	}
	env := []string{"SystemRoot=" + systemRoot}
	prefix := []string{"-test.run=^TestWindowsProcessHelper$", "--"}
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	if err := runWindowsProcess(ctx, exe, dir, append(prefix, "echo", `path with spaces and "quotes"`), env, output); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(output.Name())
	if err != nil || strings.TrimSpace(string(got)) != `path with spaces and "quotes"` {
		t.Fatalf("combined output: %q, %v", got, err)
	}
	if err := runWindowsProcess(ctx, exe, dir, append(prefix, "fail"), env, output); err == nil || !strings.Contains(err.Error(), "code 7") {
		t.Fatalf("exit error: %v", err)
	}

	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pidPath := filepath.Join(dir, "child.pid")
	done := make(chan error, 1)
	go func() { done <- runWindowsProcess(jobCtx, exe, dir, append(prefix, "tree", pidPath), env, output) }()
	requireWindowsDescendantCleanup(t, ctx, pidPath, done, cancel)
}

// Wait for the actual child PID before cancelling, then require the kernel's
// process handle to signal exit (not just the direct parent's disappearance).
func requireWindowsDescendantCleanup(t *testing.T, ctx context.Context, pidPath string, done <-chan error, cancel context.CancelFunc) {
	t.Helper()
	var descendant windows.Handle
	for descendant == 0 {
		select {
		case err := <-done:
			t.Fatalf("job stopped before starting descendant: %v", err)
		case <-ctx.Done():
			t.Fatal("descendant did not start")
		case <-time.After(30 * time.Millisecond):
			raw, err := os.ReadFile(pidPath)
			if err != nil {
				continue
			}
			pid, err := strconv.ParseUint(string(raw), 10, 32)
			if err != nil {
				continue
			}
			descendant, err = windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	defer windows.CloseHandle(descendant)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel result: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("cancel did not return")
	}
	state, err := windows.WaitForSingleObject(descendant, 3000)
	if err != nil || state != windows.WAIT_OBJECT_0 {
		t.Fatalf("descendant survived cancellation: %d %v", state, err)
	}
}
