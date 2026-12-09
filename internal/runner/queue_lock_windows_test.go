package runner

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestWindowsQueueLockRejectsOtherProcessesAndReleases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsQueueLockChild$")
	cmd.Env = append(os.Environ(), "SOURCELAB_TEST_QUEUE_LOCK_CHILD="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if msg, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || msg != "locked\n" {
		t.Fatalf("child failed to acquire lock: %q, %v", msg, err)
	}
	if f, err := openQueueLock(path); err == nil {
		f.Close()
		t.Fatal("second process acquired the existing state lock")
	}
	if err := os.Rename(path, path+".old"); err == nil {
		t.Fatal("another process renamed a lock while it was held")
	}
	if err := os.Remove(path); err == nil {
		t.Fatal("another process deleted a lock while it was held")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for {
		f, err := openQueueLock(path)
		if err == nil {
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("terminated child left a locked state file: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWindowsQueueLockChild(t *testing.T) {
	path := os.Getenv("SOURCELAB_TEST_QUEUE_LOCK_CHILD")
	if path == "" {
		t.Skip("helper process only")
	}
	f, err := openQueueLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fmt.Println("locked")
	time.Sleep(30 * time.Second)
}

func TestWindowsQueueLockRejectsHardlink(t *testing.T) {
	dir := t.TempDir()
	target, path := filepath.Join(dir, "target"), filepath.Join(dir, "lock")
	if err := os.WriteFile(target, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, path); err != nil {
		t.Fatal(err)
	}
	if f, err := openQueueLock(path); err == nil {
		f.Close()
		t.Fatal("state lock accepted an alternate name to another file")
	}
}
