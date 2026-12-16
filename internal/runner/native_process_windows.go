package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The SDK attribute number is not exported by x/sys/windows. It associates
// the child before any user code runs; never fall back to assigning after start.
const nativeJobListAttribute = 0x0002000d

var errWindowsJobCleanup = errors.New("could not verify Windows job cleanup")

type windowsJobAccounting struct {
	totalUser, totalKernel, periodUser, periodKernel                  int64
	totalFaults, totalProcesses, activeProcesses, terminatedProcesses uint32
}

func waitWindowsJobEmpty(job windows.Handle) error {
	deadline := time.Now().Add(3 * time.Second)
	for {
		var stats windowsJobAccounting
		if err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&stats)), uint32(unsafe.Sizeof(stats)), nil); err != nil {
			return errors.Join(errWindowsJobCleanup, err)
		}
		if stats.activeProcesses == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errWindowsJobCleanup
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// runWindowsProcess is a process-lifetime primitive, not an isolation
// boundary. The caller must supply an operator-trusted executable and environment
// and run it under a dedicated, unprivileged Windows account.
func runWindowsProcess(ctx context.Context, exe, dir string, args, environment []string, output *os.File) error {
	return runWindowsProcessWithToken(ctx, 0, exe, dir, args, environment, output)
}

func runWindowsProcessWithToken(ctx context.Context, worker windows.Token, exe, dir string, args, environment []string, output *os.File, caps ...windowsWorkloadLimits) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(exe) || !filepath.IsAbs(dir) || output == nil || len(environment) == 0 {
		return errors.New("native Windows process requires absolute paths, output, and explicit environment")
	}
	app, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	cwd, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	cmd, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(append([]string{exe}, args...)))
	if err != nil {
		return err
	}
	var block []uint16
	for _, entry := range environment {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" || strings.ContainsRune(entry, 0) {
			return errors.New("invalid Windows process environment")
		}
		block = append(block, utf16.Encode([]rune(entry))...)
		block = append(block, 0)
	}
	block = append(block, 0)
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create Windows job: %w", err)
	}
	defer windows.CloseHandle(job)
	if err := configureWindowsJob(job, caps...); err != nil {
		return err
	}

	attr, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return err
	}
	defer attr.Delete()
	jobs := [...]windows.Handle{job}
	if err := attr.Update(nativeJobListAttribute, unsafe.Pointer(&jobs[0]), unsafe.Sizeof(jobs)); err != nil {
		return fmt.Errorf("attach Windows job at creation: %w", err)
	}
	nul, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer nul.Close()
	current := windows.CurrentProcess()
	var handles [2]windows.Handle
	for i, f := range []*os.File{nul, output} {
		if err := windows.DuplicateHandle(current, windows.Handle(f.Fd()), current, &handles[i], 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return err
		}
		defer windows.CloseHandle(handles[i])
	}
	if err := attr.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), unsafe.Sizeof(handles)); err != nil {
		return err
	}
	start := windows.StartupInfoEx{ProcThreadAttributeList: attr.List()}
	start.StartupInfo.Cb = uint32(unsafe.Sizeof(start))
	start.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
	start.StartupInfo.StdInput, start.StartupInfo.StdOutput, start.StartupInfo.StdErr = handles[0], handles[1], handles[1]
	var proc windows.ProcessInformation
	if err := ctx.Err(); err != nil {
		return err
	}
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NO_WINDOW)
	if worker != 0 {
		err = windows.CreateProcessAsUser(worker, app, cmd, nil, nil, true, flags, &block[0], cwd, &start.StartupInfo, &proc)
	} else {
		err = windows.CreateProcess(app, cmd, nil, nil, true, flags, &block[0], cwd, &start.StartupInfo, &proc)
	}
	if err != nil {
		return fmt.Errorf("start process inside Windows job: %w", err)
	}

	defer windows.CloseHandle(proc.Process)
	defer windows.CloseHandle(proc.Thread)
	defer func() {
		if err := windows.TerminateJobObject(job, 1); err != nil {
			result = errors.Join(result, errWindowsJobCleanup, err)
			return
		}
		if err := waitWindowsJobEmpty(job); err != nil {
			result = errors.Join(result, err)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := windows.WaitForSingleObject(proc.Process, uint32((50*time.Millisecond)/time.Millisecond))
		if err != nil {
			return err
		}
		switch state {
		case windows.WAIT_OBJECT_0:
			var code uint32
			if err := windows.GetExitCodeProcess(proc.Process, &code); err != nil {
				return err
			}
			if code != 0 {
				return fmt.Errorf("Windows process exited with code %d", code)
			}
			return nil
		case uint32(windows.WAIT_TIMEOUT):
		default:
			return fmt.Errorf("unexpected Windows wait result %d", state)
		}
	}
}

func configureWindowsJob(job windows.Handle, caps ...windowsWorkloadLimits) error {
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if len(caps) > 0 {
		limits.BasicLimitInformation.LimitFlags |= windows.JOB_OBJECT_LIMIT_JOB_MEMORY
		limits.JobMemoryLimit = uintptr(caps[0].memoryMiB) << 20
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return fmt.Errorf("set Windows job limits: %w", err)
	}
	if len(caps) > 0 {
		info := struct{ flags, rate uint32 }{0x1 | 0x4, caps[0].cpuRate}
		const cpuRateControlInformation = 15
		if _, err := windows.SetInformationJobObject(job, cpuRateControlInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			return fmt.Errorf("set Windows job CPU limit: %w", err)
		}
	}

	return nil
}
