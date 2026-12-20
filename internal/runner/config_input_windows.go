package runner

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

func readConfigInput(path string) ([]byte, error) {
	return readWindowsPrivateInput(path, maxConfig)
}

func readSecretInput(path string, maximum int) ([]byte, error) {
	return readWindowsPrivateInput(path, maximum+2)
}

// Set only when packaging the Runner with the checksum-verified upstream
// release. A standalone go build has no implicit executable to trust.
var windowsBundleDigest string

func platformBundledLore() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	programFiles, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", err
	}
	return installedWindowsLore(programFiles, exe, windowsBundleDigest)
}

func bundleReparsePoint(info os.FileInfo) bool {
	attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
