//go:build !windows

package runner

import (
	"errors"
	"io"
	"os"
	"syscall"
)

func readConfigInput(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxConfig {
		return nil, errors.New("runner config must be a regular TOML file no larger than 32 KiB")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("cannot read runner config")
	}
	return b, nil
}

func readSecretInput(path string, maximum int) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("cannot read runner secret")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > int64(maximum+2) {
		return nil, errors.New("secret must be a private regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(maximum+3)))
	if err != nil || len(b) > maximum+2 {
		return nil, errors.New("cannot read bounded runner secret")
	}
	return b, nil
}

func platformBundledLore() (string, error) {
	return "", errors.New("windows-native executor requires Windows")
}

func bundleReparsePoint(os.FileInfo) bool { return false }
