package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Keep this directory shape in sync with the Windows package's VERSION format.
var windowsReleaseDir = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

// The installer creates Program Files/SourceLab Runner/<version>/bin and
// the protected parent. Never search PATH, the working directory, another
// version, or the directory of a standalone/uninstalled executable.
func installedWindowsLore(programFiles, exe, expectedDigest string) (string, error) {
	layoutErr := errors.New("lore_binary is required outside the versioned Windows Runner installation")
	if len(expectedDigest) != sha256.Size*2 || !filepath.IsAbs(programFiles) || !filepath.IsAbs(exe) || filepath.Clean(exe) != exe {
		return "", layoutErr
	}
	base := filepath.Join(programFiles, "SourceLab Runner")
	bin := filepath.Dir(exe)
	version := filepath.Dir(bin)
	if !strings.EqualFold(filepath.Base(exe), "sourcelab-runner.exe") ||
		!strings.EqualFold(filepath.Base(bin), "bin") || !strings.EqualFold(filepath.Dir(version), base) ||
		len(filepath.Base(version)) > 125 || !windowsReleaseDir.MatchString(filepath.Base(version)) {
		return "", layoutErr
	}
	for _, dir := range []string{base, version, bin} {
		info, err := os.Lstat(dir)
		if err != nil || info.Mode().Type() != os.ModeDir || bundleReparsePoint(info) {
			return "", layoutErr
		}
	}
	if info, err := os.Lstat(exe); err != nil || !info.Mode().IsRegular() || bundleReparsePoint(info) {
		return "", layoutErr
	}
	lore := filepath.Join(bin, "lore.exe")
	info, err := os.Lstat(lore)
	if err != nil || !info.Mode().IsRegular() || bundleReparsePoint(info) {
		return "", errors.New("this Windows Runner installation has no regular bundled lore.exe; reinstall the verified package or set lore_binary explicitly")
	}
	// Bind the implicit executable to this Runner's verified package, not a
	// file that just happens to have the expected name/version. Check once at
	// startup; the installer ACL protects the version directory during use.
	source, err := os.Open(lore)
	if err != nil {
		return "", errors.New("could not read the bundled Windows Lore CLI")
	}
	defer source.Close()
	h := sha256.New()
	if _, err = io.Copy(h, source); err != nil || hex.EncodeToString(h.Sum(nil)) != expectedDigest {
		return "", errors.New("bundled lore.exe does not match this Windows Runner package; reinstall the verified package")
	}
	return lore, nil
}
