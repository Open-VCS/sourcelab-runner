//go:build !windows

package runner

import (
	"errors"
	"os"
	"path/filepath"
)

func openRunnerState(root string) (*os.File, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return nil, errors.New("runner state directory must not use symlinks")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, errors.New("runner state directory must be private (mode 0700)")
	}
	return nil, nil
}

func publishQueueFile(dir, from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	root, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(root.Sync(), root.Close())
}

func openPrivateOutputFile(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("managed output must be a private regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() || current.Mode().Perm() != 0600 {
		f.Close()
		return nil, errors.New("managed output changed while opening")
	}
	return f, nil
}
