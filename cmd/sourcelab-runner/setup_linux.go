//go:build linux

package main

import (
	"crypto/rand"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

//go:embed runner.example.toml
var setupExample string

//go:embed runner.shared.example.toml
var sharedSetupExample string

//go:embed runner.kubernetes.example.toml
var kubernetesSetupExample string

func runSetup(args []string) error {
	fs := flag.NewFlagSet("sourcelab-runner setup", flag.ContinueOnError)
	shared := fs.Bool("shared", false, "prepare separate instance/team Runner files")
	kube := fs.Bool("kubernetes", false, "prepare separate shared Kubernetes Runner files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *shared && *kube {
		return errors.New("usage: sudo sourcelab-runner setup [--shared | --kubernetes]")
	}
	if os.Geteuid() != 0 {
		return errors.New("setup needs root to prepare /etc; run it with sudo")
	}
	if err := prepareSetupFiles("/etc", 0, 0, *shared, *kube); err != nil {
		return err
	}
	if *kube {
		fmt.Println("Root-only Kubernetes Runner files are ready in /etc/sourcelab-runner. Configure the Kubernetes worker and its three credential files before starting it.")
		return nil
	}
	if *shared {
		fmt.Println("Root-only shared Runner files are ready in /etc/sourcelab-runner. Configure shared.toml and shared-runner-token before enabling sourcelab-runner-shared.service.")
		return nil
	}
	fmt.Println("Root-only Runner files are ready in /etc/sourcelab-runner. Fill in the config and tokens before enabling the service.")
	return nil
}

const setupDir = "sourcelab-runner"

func prepareSetup(configParent string, administrator, adminGroup int) error {
	return prepareSetupMode(configParent, administrator, adminGroup, false)
}

func prepareSetupMode(configParent string, administrator, adminGroup int, shared bool) error {
	return prepareSetupFiles(configParent, administrator, adminGroup, shared, false)
}

func prepareSetupFiles(configParent string, administrator, adminGroup int, shared, kube bool) error {
	configRoot, err := openSetupParent(configParent, administrator)
	if err != nil {
		return err
	}
	defer unix.Close(configRoot)
	config, err := openSetupDir(configRoot, setupDir, administrator, adminGroup, 0o700)
	if err != nil {
		return fmt.Errorf("prepare configuration directory: %w", err)
	}
	defer unix.Close(config)

	type setupFile struct{ name, contents string }
	files := []setupFile{
		{"runner.toml", setupExample},
		{"runner-token", ""},
		{"lore-token", ""},
	}
	if shared {
		files = []setupFile{{"shared.toml", sharedSetupExample}, {"shared-runner-token", ""}}
	}
	if kube {
		files = []setupFile{{"kubernetes.toml", kubernetesSetupExample}, {"kubernetes-runner-token", ""}, {"kubernetes-controller-token", ""}, {"kubernetes-ca.pem", ""}}
	}
	for _, f := range files {
		if err := publishSetupFile(config, f.name, f.contents, administrator, adminGroup, 0o600); err != nil {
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
