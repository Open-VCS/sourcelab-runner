package runner

import (
	"os"
	"path/filepath"
)

func openRunnerState(root string) (*os.File, error) {
	h, err := openWindowsProtectedPath(root, true)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), filepath.Base(root)), nil
}
