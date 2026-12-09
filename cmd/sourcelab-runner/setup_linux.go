//go:build linux

package main

import (
	"crypto/rand"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/user"
	"strconv"

	"golang.org/x/sys/unix"
)

//go:embed runner.example.toml
var setupExample string

func runSetup(args []string) error {
	fs := flag.NewFlagSet("sourcelab-runner setup", flag.ContinueOnError)
	name := fs.String("user", os.Getenv("SUDO_USER"), "existing non-root runner account")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: sudo sourcelab-runner setup [-user username]")
	}
	if os.Geteuid() != 0 {
		return errors.New("setup needs root to prepare /etc and /var/lib; run it with sudo")
	}
	if *name == "" {
		return errors.New("specify the existing non-root runner account with -user")
	}
	account, err := user.Lookup(*name)
	if err != nil {
		return fmt.Errorf("look up runner account %q: %w", *name, err)
	}
	uid, uidErr := strconv.Atoi(account.Uid)
	gid, gidErr := strconv.Atoi(account.Gid)
	if uidErr != nil || gidErr != nil || uid <= 0 || gid <= 0 || uint64(uid) >= uint64(^uint32(0)) || uint64(gid) >= uint64(^uint32(0)) {
		return errors.New("runner setup requires a non-root user and primary group")
	}
	if err := prepareSetup("/etc", "/var/lib", 0, uid, gid); err != nil {
		return err
	}
	fmt.Printf("Runner files are ready for %s. Fill in /etc/sourcelab-runner/runner.toml and the two token files before starting Runner.\n", account.Username)
	return nil
}

const setupDir = "sourcelab-runner"

func prepareSetup(configParent, stateParent string, administrator, runnerUID, runnerGID int) error {
	configRoot, err := openSetupParent(configParent, administrator)
	if err != nil {
		return err
	}
	defer unix.Close(configRoot)
	stateRoot, err := openSetupParent(stateParent, administrator)
	if err != nil {
		return err
	}
	defer unix.Close(stateRoot)

	config, err := openSetupDir(configRoot, setupDir, administrator, runnerGID, 0o750)
	if err != nil {
		return fmt.Errorf("prepare configuration directory: %w", err)
	}
	defer unix.Close(config)
	// The worker creates its state subdirectory itself. The setup process
	// never follows a path inside a directory the worker can write to.
	state, err := openSetupDir(stateRoot, setupDir, runnerUID, runnerGID, 0o700)
	if err != nil {
		return fmt.Errorf("prepare state directory: %w", err)
	}
	defer unix.Close(state)

	for _, f := range []struct {
		name, contents string
		uid            int
		mode           uint32
	}{
		{"runner.toml", setupExample, administrator, 0o640},
		{"runner-token", "", runnerUID, 0o600},
		{"lore-token", "", runnerUID, 0o600},
	} {
		if err := publishSetupFile(config, f.name, f.contents, f.uid, runnerGID, f.mode); err != nil {
			return fmt.Errorf("prepare /etc/sourcelab-runner/%s: %w", f.name, err)
		}
	}
	return nil
}

const directoryOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func openSetupParent(path string, administrator int) (int, error) {
	fd, err := unix.Open(path, directoryOpenFlags, 0)
	if err != nil {
		return -1, fmt.Errorf("open trusted setup parent %q: %w", path, err)
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err != nil || int(st.Uid) != administrator || st.Mode&0o022 != 0 {
		unix.Close(fd)
		if err != nil {
			return -1, fmt.Errorf("inspect setup parent %q: %w", path, err)
		}
		return -1, fmt.Errorf("setup parent %q must be administrator-owned and not writable by other users", path)
	}
	return fd, nil
}

func openSetupDir(parent int, name string, uid, gid int, mode uint32) (int, error) {
	// Always create privately before assigning its intended ownership.
	err := unix.Mkdirat(parent, name, 0o700)
	created := err == nil
	if !created && !errors.Is(err, unix.EEXIST) {
		return -1, err
	}
	fd, err := unix.Openat(parent, name, directoryOpenFlags, 0)
	if err != nil {
		return -1, err
	}
	ok := false
	defer func() {
		if !ok {
			unix.Close(fd)
		}
	}()
	if created {
		if err := unix.Fchown(fd, uid, gid); err != nil {
			return -1, err
		}
		if err := unix.Fchmod(fd, mode); err != nil {
			return -1, err
		}
	} else {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return -1, err
		}
		if int(st.Uid) != uid || int(st.Gid) != gid || st.Mode&0o7777 != mode {
			return -1, fmt.Errorf("existing directory has different ownership or permissions; left unchanged (expected uid %d, gid %d, mode %04o)", uid, gid, mode)
		}
	}
	ok = true
	return fd, nil
}

func publishSetupFile(dir int, name, contents string, uid, gid int, mode uint32) error {
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	existing, err := unix.Openat(dir, name, flags, 0)
	if err == nil {
		defer unix.Close(existing)
		var st unix.Stat_t
		if err := unix.Fstat(existing, &st); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 ||
			int(st.Uid) != uid || int(st.Gid) != gid || st.Mode&0o7777 != mode {
			return fmt.Errorf("existing file is not a private regular file with expected uid %d, gid %d, mode %04o; left unchanged", uid, gid, mode)
		}
		return nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return err
	}

	tmp := ".setup-" + rand.Text()
	fd, err := unix.Openat(dir, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dir, tmp, 0)
	f := os.NewFile(uintptr(fd), tmp)
	werr := f.Chown(uid, gid)
	if werr == nil {
		_, werr = f.WriteString(contents)
	}
	if werr == nil {
		werr = f.Chmod(os.FileMode(mode))
	}
	if werr == nil {
		werr = f.Sync()
	}
	if err := errors.Join(werr, f.Close()); err != nil {
		return err
	}
	// Publish without replacement, even if another setup ran concurrently.
	return unix.Linkat(dir, tmp, dir, name, 0)
}
