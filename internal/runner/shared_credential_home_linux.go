package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func validateCredentialRoot(path string) error {
	reject := errors.New("shared runner credential directory must be private, owned by the runner and on noswap tmpfs")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return reject
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return reject
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return reject
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	var fs unix.Statfs_t
	if unix.Fstat(fd, &st) != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&07777 != 0700 ||
		unix.Fstatfs(fd, &fs) != nil || fs.Type != unix.TMPFS_MAGIC {
		return reject
	}
	var mount unix.Statx_t
	if unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &mount) != nil || mount.Mask&unix.STATX_MNT_ID == 0 {
		return reject
	}
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || !noSwapMount(string(info), mount.Mnt_id) {
		return reject
	}
	return nil
}

func noSwapMount(info string, id uint64) bool {
	for _, line := range strings.Split(info, "\n") {
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		before, after := strings.Fields(pre), strings.Fields(post)
		if len(before) < 6 || len(after) != 3 || before[0] != strconv.FormatUint(id, 10) || after[0] != "tmpfs" {
			continue
		}
		for _, option := range strings.Split(after[2], ",") {
			if option == "noswap" {
				return true
			}
		}
	}
	return false
}
