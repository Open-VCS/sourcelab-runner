package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsWorkerNoControl = windows.WRITE_DAC | windows.WRITE_OWNER | windows.GENERIC_ALL | windows.GENERIC_WRITE
const windowsWorkerReadOnly = windowsWorkerNoControl | windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES | windows.DELETE | 0x40 /* FILE_DELETE_CHILD */

// runDedicatedWindowsWorkload requires an operator-provisioned, separately
// authenticated primary token, tool ACL and workspace ACL. It does not
// provide a sandbox and must not be wired to pool/shared workload admission.
func runDedicatedWindowsWorkload(ctx context.Context, worker windows.Token, exe, workspace string, args []string, out io.Writer, caps ...windowsWorkloadLimits) error {
	if worker == 0 || out == nil {
		return errors.New("Windows dedicated workload requires a primary worker token and bounded output sink")
	}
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
	u, err := worker.GetTokenUser()
	if err != nil {
		return err
	}
	// The trusted executable is never resolved from the workspace or PATH.
	// Keep both handles to prevent concurrent deletion of the validated nodes.
	if strings.EqualFold(filepath.VolumeName(workspace), filepath.VolumeName(exe)) {
		rel, err := filepath.Rel(workspace, exe)
		if err != nil || rel == "." || (!strings.HasPrefix(rel, `..\`) && rel != "..") {
			return errors.New("Windows workspace must not contain the trusted executable")
		}
	}

	tool, err := openWindowsPathWithACL(exe, false, u.User.Sid, windowsWorkerReadOnly)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(tool)
	work, err := openWindowsPathWithACL(workspace, true, u.User.Sid, windowsWorkerNoControl)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(work)
	env, err := windowsWorkloadEnvironment(workspace)
	if err != nil {
		return err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(out, reader)
		// If the sink fails, continue draining until the contained process exits.
		// A failed log sink must not block the workload or produce success.
		if err != nil {
			_, _ = io.Copy(io.Discard, reader)
		}
		drained <- err
	}()
	procErr := runWindowsProcessWithToken(ctx, worker, exe, workspace, args, env, writer, caps...)
	writer.Close()
	if errors.Is(procErr, errWindowsJobCleanup) {
		reader.Close()
	}
	return errors.Join(procErr, <-drained)
}

func checkWindowsWorkerToken(worker windows.Token) error {
	var typ, used uint32
	if err := windows.GetTokenInformation(worker, windows.TokenType, (*byte)(unsafe.Pointer(&typ)), 4, &used); err != nil {
		return err
	}
	if typ != windows.TokenPrimary {
		return errors.New("Windows worker token is not primary")
	}
	if err := windows.GetTokenInformation(worker, windows.TokenPrivileges, nil, 0, &used); !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return errors.New("cannot inspect Windows worker privileges")
	}
	if used < 8 || used > 64<<10 {
		return errors.New("invalid Windows worker privileges")
	}
	raw := make([]byte, used)
	if err := windows.GetTokenInformation(worker, windows.TokenPrivileges, &raw[0], uint32(len(raw)), &used); err != nil {
		return err
	}
	options := (*windows.Tokenprivileges)(unsafe.Pointer(&raw[0]))
	if unsafe.Offsetof(options.Privileges)+uintptr(options.PrivilegeCount)*unsafe.Sizeof(options.Privileges[0]) > uintptr(used) {
		return errors.New("invalid Windows worker privilege count")
	}
	for _, name := range []string{"SeAssignPrimaryTokenPrivilege", "SeBackupPrivilege", "SeCreateTokenPrivilege", "SeDebugPrivilege", "SeImpersonatePrivilege", "SeLoadDriverPrivilege", "SeRestorePrivilege", "SeTakeOwnershipPrivilege", "SeTcbPrivilege"} {
		ptr, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return err
		}
		var luid windows.LUID
		if err := windows.LookupPrivilegeValue(nil, ptr, &luid); err != nil {
			return err
		}
		for _, enabled := range options.AllPrivileges() {
			if enabled.Luid == luid {
				return errors.New("Windows worker token carries elevated privileges")
			}
		}
	}
	return nil
}

func windowsWorkloadEnvironment(workspace string) ([]string, error) {
	root, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return nil, err
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	return []string{"PATH=" + system, "SystemRoot=" + root, "TEMP=" + workspace, "TMP=" + workspace, "USERPROFILE=" + workspace}, nil
}
