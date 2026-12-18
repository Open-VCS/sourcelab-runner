package runner

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func TestWindowsVersionedBundleSelection(t *testing.T) {
	programFiles := filepath.Join(t.TempDir(), "Program Files")
	base := filepath.Join(programFiles, "SourceLab Runner")
	digest := func(exe string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(filepath.Base(filepath.Dir(filepath.Dir(exe))))))
	}
	install := func(ver string) (string, string) {
		t.Helper()
		dir := filepath.Join(base, ver, "bin")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		runner, lore := filepath.Join(dir, "sourcelab-runner.exe"), filepath.Join(dir, "lore.exe")
		for _, p := range []string{runner, lore} {
			if err := os.WriteFile(p, []byte(ver), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return runner, lore
	}
	selectOwn := func(exe, want string) {
		t.Helper()
		got, err := installedWindowsLore(programFiles, exe, digest(exe))
		if got != want || err != nil {
			t.Fatalf("selected %q, %v; want %q", got, err, want)
		}
	}
	reject := func(exe string) {
		t.Helper()
		if got, err := installedWindowsLore(programFiles, exe, digest(exe)); got != "" || err == nil {
			t.Fatalf("selected %q for %q", got, exe)
		}
	}
	one, oldLore := install("1.0.0")
	t.Run("fresh install", func(t *testing.T) { selectOwn(one, oldLore) })
	two, newLore := install("1.1.0-rc.1")
	t.Run("side by side", func(t *testing.T) { selectOwn(two, newLore); selectOwn(one, oldLore) })
	t.Run("missing never borrows", func(t *testing.T) {
		t.Setenv("PATH", filepath.Dir(oldLore))
		if err := os.Rename(newLore, newLore+".away"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Rename(newLore+".away", newLore); err != nil {
				t.Error(err)
			}
		})
		reject(two)
		selectOwn(one, oldLore)
	})
	for _, name := range []string{".install-stage", "latest", "v1.0.0"} {
		t.Run("non-version "+name, func(t *testing.T) { exe, _ := install(name); reject(exe) })
	}
	t.Run("loose install", func(t *testing.T) { reject(filepath.Join(filepath.Dir(base), "bin", "sourcelab-runner.exe")) })
	for _, target := range []string{filepath.Dir(two), two, newLore} {
		t.Run("link rejected "+filepath.Base(target), func(t *testing.T) {
			real := target + ".real"
			if err := os.Rename(target, real); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Rename(real, target); err != nil {
					t.Error(err)
				}
			})
			if err := os.Symlink(real, target); err != nil {
				// Some local Windows accounts cannot create symlinks; junction
				// protection is also enforced through the native attribute bit.
				if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
					t.Skip("creating a test symlink requires Windows Developer Mode or the symlink privilege")
				}
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Remove(target); err != nil {
					t.Error(err)
				}
			})
			reject(two)
		})
	}
	t.Run("standalone build has no implicit binary", func(t *testing.T) {
		if p, err := installedWindowsLore(programFiles, two, ""); p != "" || err == nil {
			t.Fatalf("selected %q for an unpackaged build", p)
		}
	})
	t.Run("bytes from different version refused", func(t *testing.T) {
		if p, err := installedWindowsLore(programFiles, two, digest(one)); p != "" || err == nil {
			t.Fatalf("selected %q for wrong package digest", p)
		}
	})
	t.Run("old directory removed", func(t *testing.T) {
		if err := os.RemoveAll(filepath.Dir(filepath.Dir(one))); err != nil {
			t.Fatal(err)
		}
		selectOwn(two, newLore)
		reject(one)
	})
}
