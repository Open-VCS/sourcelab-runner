//go:build linux

package runner

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func readKubeCredential(path string, maximum int64) ([]byte, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || strings.HasPrefix(resolved, "/run/secrets/kubernetes.io/") || strings.HasPrefix(resolved, "/var/run/secrets/kubernetes.io/") {
		return nil, errors.New("default Kubernetes credentials are not accepted")
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errors.New("Kubernetes credential unavailable")
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() ||
		st.Nlink != 1 || st.Mode&0o7777 != 0400 && st.Mode&0o7777 != 0600 || st.Size < 1 || st.Size > maximum {
		return nil, errors.New("Kubernetes credentials must be private regular files owned by the dedicated worker")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > maximum {
		return nil, errors.New("cannot read bounded Kubernetes credential")
	}
	return raw, nil
}
func trimKubeBearer(raw []byte) string {
	return strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
}
