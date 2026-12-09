package kubernetesexecutor

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStagedSourceRoundTrip(t *testing.T) {
	checkout, spool, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	mkdir := func(name string) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(checkout, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, contents string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(checkout, name), []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
	}
	mkdir(".git")
	mkdir(".LORE")
	mkdir("assets")
	write(".git/auth", "checkout transport secret", 0600)
	write(".LORE/auth", "Lore transport secret", 0600)
	write("assets/hello.txt", "hello from Lore", 0600)
	longName := "assets/" + strings.Repeat("a", 110)
	write(longName, "an executable", 0700)
	limits := SourceLimits{ArchiveBytes: 32 << 10, FileBytes: 16 << 10, Entries: 8}
	first, err := StageSource(context.Background(), checkout, spool, limits)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := StageSource(context.Background(), checkout, spool, limits)
	if err != nil {
		t.Fatal(err)
	}
	if first.Manifest() != second.Manifest() {
		t.Fatal("identical checkout did not generate identical archive")
	}
	archive, err := io.ReadAll(second)
	if err != nil {
		t.Fatal(err)
	}
	if err = second.Close(); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(archive, []byte("transport secret")) {
		t.Fatal("checkout tool metadata crossed staging")
	}
	if err := ReceiveSource(context.Background(), workspace, first, first.Manifest(), limits); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(workspace, "source", "assets", "hello.txt"))
	if err != nil || string(got) != "hello from Lore" {
		t.Fatalf("content=%q err=%v", got, err)
	}
	info, err := os.Stat(filepath.Join(workspace, "source", longName))
	if err != nil || info.Mode().Perm()&0100 == 0 {
		t.Fatalf("missing executable: %v", err)
	}
	if err := ReceiveSource(context.Background(), workspace, bytes.NewReader(archive), first.Manifest(), limits); err == nil {
		t.Fatal("rewrote already staged source")
	}
}

func TestStageSourceRejectsUnsafeCheckout(t *testing.T) {
	for _, mode := range []string{"symlink", "spool inside checkout", "file budget", "archive budget", "entry budget", "cancellation"} {
		t.Run(mode, func(t *testing.T) {
			checkout, spool := t.TempDir(), t.TempDir()
			limits := SourceLimits{ArchiveBytes: 4096, FileBytes: 1024, Entries: 2}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch mode {
			case "symlink":
				if err := os.Symlink(spool, filepath.Join(checkout, "link")); err != nil {
					t.Skipf("symlink unavailable")
				}
			case "spool inside checkout":
				spool = checkout
			case "file budget":
				limits.FileBytes = 1
			case "archive budget":
				limits.ArchiveBytes = 1536
				limits.FileBytes = 512
			case "entry budget":
				limits.Entries = 1
			case "cancellation":
				cancel()
			}
			for _, name := range []string{"a", "b"} {
				if err := os.WriteFile(filepath.Join(checkout, name), []byte("test"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			staged, err := StageSource(ctx, checkout, spool, limits)
			if err == nil {
				staged.Close()
				t.Fatal("unsafe checkout staged")
			}
			files, err := filepath.Glob(filepath.Join(spool, "*.tar"))
			if err != nil || len(files) != 0 {
				t.Fatal("orphaned archive")
			}
		})
	}
}

func TestReceiveSourceDoesNotPublishPartialOrUnsafeData(t *testing.T) {
	for _, mode := range []string{"traversal", "absolute path", "git metadata", "Lore metadata", "symlink", "hardlink", "device", "setuid", "duplicate", "truncated", "wrong digest", "trailing data", "budget", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			limits := SourceLimits{ArchiveBytes: 8192, FileBytes: 2048, Entries: 4}
			workspace := t.TempDir()
			var buf bytes.Buffer
			w := tar.NewWriter(&buf)
			h := &tar.Header{Name: "file.txt", Typeflag: tar.TypeReg, Size: 4, Mode: 0644}
			switch mode {
			case "traversal":
				h.Name = "../outside"
			case "absolute path":
				h.Name = "/etc/passwd"
			case "git metadata":
				h.Name = ".git"
			case "Lore metadata":
				h.Name = ".lore"
			case "symlink":
				h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, "/tmp", 0
			case "hardlink":
				h.Typeflag, h.Linkname, h.Size = tar.TypeLink, "/tmp", 0
			case "device":
				h.Typeflag, h.Size = tar.TypeChar, 0
			case "setuid":
				h.Mode = 04755
			case "budget":
				limits.FileBytes = 3
			}
			n := 1
			if mode == "duplicate" {
				n = 2
			}
			for range n {
				if err := w.WriteHeader(h); err != nil {
					t.Fatal(err)
				}
				if h.Size > 0 {
					if _, err := w.Write([]byte("test")); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			raw := buf.Bytes()
			m := SourceManifest{Bytes: int64(len(raw)), SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
			switch mode {
			case "truncated":
				raw = raw[:len(raw)-512]
			case "wrong digest":
				m.SHA256 = strings.Repeat("a", 64)
			case "trailing data":
				raw = append(raw, 1)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled" {
				cancel()
			}
			if err := ReceiveSource(ctx, workspace, bytes.NewReader(raw), m, limits); err == nil {
				t.Fatal("invalid archive accepted")
			}
			files, err := os.ReadDir(workspace)
			if err != nil || len(files) != 0 {
				t.Fatalf("invalid archive published or temporary files retained: %v %v", files, err)
			}
		})
	}
}
