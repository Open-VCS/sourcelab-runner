package runner

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func openRunnerState(root string) (*os.File, error) {
	h, err := openWindowsProtectedPath(root, true)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), filepath.Base(root)), nil
}

// Flush the temporary file before calling this helper. On Windows the
// commit is a same-volume, write-through rename; flushing a directory
// handle with File.Sync is not supported and rejects a valid state folder.
func publishQueueFile(_ string, from, to string) error {
	src, err := windows.UTF16PtrFromString(`\\?\` + from)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(`\\?\` + to)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(src, dst, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "commit queue record", Old: from, New: to, Err: err}
	}
	return nil
}

func openPrivateOutputFile(path string) (*os.File, error) {
	h, err := openWindowsProtectedPath(path, false)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), filepath.Base(path)), nil
}
