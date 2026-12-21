package runner

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type windowsWorkloadLimits struct {
	memoryMiB int
	cpuRate   uint32
}
type dedicatedWindowsBackend struct {
	worker   windows.Token
	workRoot windows.Handle
	limits   windowsWorkloadLimits
}

func isNativeCleanupFailure(err error) bool { return errors.Is(err, errWindowsJobCleanup) }

func (b *dedicatedWindowsBackend) start(_ context.Context, c Config) error {
	root, err := openWindowsProtectedPath(c.Windows.WorkDirectory, true)
	if err != nil {
		return errors.New("Windows Runner workspace root must exist and be private with a protected ACL")
	}
	b.workRoot = root
	worker, err := windowsLocalBatchToken(c.Windows.WorkerAccount, c.Windows.WorkerPasswordFile)
	if err != nil {
		return err
	}
	b.worker = worker
	supervisor, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return err
	}
	defer supervisor.Close()
	if err := separatelyOwnedWindowsWorker(supervisor, worker); err != nil {
		return err
	}
	if err := checkWindowsWorkerToken(worker); err != nil {
		return err
	}
	b.limits = windowsWorkloadLimits{c.MemoryMiB, uint32(min(10000, max(1, c.CPUs*10000/runtime.NumCPU())))}
	probe, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(probe)
	if err := configureWindowsJob(probe, b.limits); err != nil {
		return err
	}
	user, err := worker.GetTokenUser()
	if err != nil {
		return err
	}
	commands := [][]string{c.Command}
	if c.windowsPipeline() {
		commands = nil
		for _, argv := range c.Windows.Actions {
			commands = append(commands, argv)
		}
	}
	for _, argv := range commands {
		tool, err := openWindowsPathWithACL(argv[0], false, user.User.Sid, windowsWorkerReadOnly)
		if err != nil {
			return errors.New("Windows Runner operator executable must have a worker read-only ACL")
		}
		windows.CloseHandle(tool)
	}
	return nil
}

func (b *dedicatedWindowsBackend) close() {
	if b.worker != 0 {
		b.worker.Close()
	}
	if b.workRoot != 0 {
		windows.CloseHandle(b.workRoot)
	}
}

func windowsLocalBatchToken(account, path string) (windows.Token, error) {
	raw, err := readWindowsPrivateInput(path, 1024)
	if err != nil {
		return 0, errors.New("Windows worker credential file is unavailable or not private")
	}
	defer clear(raw)
	text := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if text == "" || strings.ContainsAny(text, "\x00\r\n") {
		return 0, errors.New("invalid Windows worker credential file")
	}
	secret := append(utf16.Encode([]rune(text)), 0)
	defer clear(secret)
	user, err := windows.UTF16PtrFromString(account)
	if err != nil {
		return 0, errors.New("invalid Windows worker account")
	}
	domain, _ := windows.UTF16PtrFromString(".")
	var worker windows.Token
	call := windows.NewLazySystemDLL("advapi32.dll").NewProc("LogonUserW")
	ok, _, callErr := call.Call(uintptr(unsafe.Pointer(user)), uintptr(unsafe.Pointer(domain)), uintptr(unsafe.Pointer(&secret[0])), 4, 0, uintptr(unsafe.Pointer(&worker)))
	runtime.KeepAlive(secret)
	if ok == 0 {
		return 0, errors.Join(errors.New("Windows worker local batch logon failed"), callErr)
	}
	return worker, nil
}

func (b *dedicatedWindowsBackend) work(c Config, j job) string {
	return filepath.Join(c.Windows.WorkDirectory, "job-"+j.key())
}

func (b *dedicatedWindowsBackend) recoverInterrupted(c Config, j job) error {
	// The previous supervisor owned the only non-inheritable Job Object
	// handle. Process death closes it and the Windows kernel kills its members.
	// Keep any directory we cannot remove and refuse further intake.
	if err := os.RemoveAll(b.work(c, j)); err != nil {
		return errors.Join(errWindowsJobCleanup, err)
	}
	return nil
}

func (b *dedicatedWindowsBackend) build(ctx context.Context, c Config, j job, checkout string, out io.Writer) (result error) {
	commands, err := resolveWindowsWorkload(c, j, checkout)
	if err != nil {
		return err
	}
	work := b.work(c, j)
	if err := os.Mkdir(work, 0700); err != nil {
		return errors.New("cannot create Windows workload directory")
	}
	defer func() {
		if !errors.Is(result, errWindowsJobCleanup) {
			result = errors.Join(result, b.recoverInterrupted(c, j))
		}
	}()
	if err := copyWindowsCheckout(ctx, checkout, work, int64(c.Windows.CheckoutMiB)<<20); err != nil {
		return err
	}
	var capture *os.File
	if c.windowsOutputs() && c.PublishArtifacts {
		// Fresh supervisor-only directory, after copying the checkout and before granting the
		// worker any access. Never open a worker-supplied filename after execution.
		capture, err = os.OpenFile(filepath.Join(work, windowsArtifactFile), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return errArtifactExport
		}
		defer capture.Close()
	}
	if err := grantPrivateWindowsWorkspace(work, b.worker); err != nil {
		return err
	}
	err = runWindowsCommands(ctx, commands, out, func(argv []string) error {
		return runDedicatedWindowsWorkload(ctx, b.worker, argv[0], work, argv[1:], out, b.limits)
	})
	if err != nil || capture == nil {
		return err
	}
	// All action process trees are gone at this point. Only copy the original
	// open file into the supervisor's private scratch, before deleting work.
	return stageWindowsArtifact(ctx, capture, filepath.Dir(checkout))
}

func copyWindowsCheckout(ctx context.Context, checkout, work string, left int64) error {
	// Source is a supervisor-only immutable checkout; the worker is not
	// granted access to the copied tree until the copy has fully completed.
	entries := 0
	return filepath.WalkDir(checkout, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == checkout {
			return nil
		}
		entries++
		if entries > 100000 {
			return errors.New("Windows checkout exceeds entry limit")
		}
		rel, err := filepath.Rel(checkout, p)
		if err != nil {
			return err
		}
		if strings.EqualFold(strings.Split(rel, string(filepath.Separator))[0], ".lore") {
			return errors.New("Windows workload cannot receive native checkout metadata")
		}
		target := filepath.Join(work, rel)
		if d.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if !d.Type().IsRegular() {
			return errors.New("Windows checkout contains nonregular content")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > left {
			return errors.New("Windows checkout exceeds configured copy limit")
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		n, err := io.Copy(dst, io.LimitReader(src, info.Size()+1))
		closeErr := dst.Close()
		if err != nil || closeErr != nil || n != info.Size() {
			return errors.New("could not safely copy Windows checkout data")
		}
		left -= n
		return nil
	})
}

func grantPrivateWindowsWorkspace(work string, worker windows.Token) error {
	supervisor, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return err
	}
	defer supervisor.Close()
	owner, err := supervisor.GetTokenUser()
	if err != nil {
		return err
	}
	user, err := worker.GetTokenUser()
	if err != nil {
		return err
	}
	// Native ACL inheritance applies the worker's Modify grant to the
	// already-copied children. The workspace root itself denies worker DELETE.
	a := "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + owner.User.Sid.String() + ")(A;;0x1201bf;;;" + user.User.Sid.String() + ")(A;OICIIO;0x1301bf;;;" + user.User.Sid.String() + ")"
	sd, err := windows.SecurityDescriptorFromString(a)
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(work, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}
