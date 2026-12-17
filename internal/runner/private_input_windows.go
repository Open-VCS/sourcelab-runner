package runner

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errWindowsPrivateInput = errors.New("Windows Runner input must be a private local file or state directory")

// openWindowsProtectedPath opens each component relative to the preceding
// directory handle. It never resolves a reparse point, even in the middle
// of the path; the handle inspected is the handle returned to the caller.
func openWindowsProtectedPath(path string, directory bool) (windows.Handle, error) {
	return openWindowsPathWithACL(path, directory, nil, 0)
}

func openWindowsPathWithACL(path string, directory bool, worker *windows.SID, workerDeny windows.ACCESS_MASK) (windows.Handle, error) {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path[2:], ":\x00\r\n/") || len(path) <= 3 {
		return 0, errWindowsPrivateInput
	}
	drive, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil || windows.GetDriveType(drive) != windows.DRIVE_FIXED {
		return 0, errWindowsPrivateInput
	}
	parent, err := windows.CreateFile(drive, windows.FILE_TRAVERSE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, errWindowsPrivateInput
	}
	defer func() {
		if parent != 0 {
			windows.CloseHandle(parent)
		}
	}()
	parts := strings.Split(path[3:], `\`)
	for i, part := range parts {
		if part == "" || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return 0, errWindowsPrivateInput
		}
		leaf := i == len(parts)-1
		name, err := windows.NewNTUnicodeString(part)
		if err != nil {
			return 0, errWindowsPrivateInput
		}
		oa := windows.OBJECT_ATTRIBUTES{RootDirectory: parent, ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
		oa.Length = uint32(unsafe.Sizeof(oa))
		var h windows.Handle
		var status windows.IO_STATUS_BLOCK
		opts := uint32(windows.FILE_SYNCHRONOUS_IO_NONALERT | windows.FILE_OPEN_REPARSE_POINT)
		access := uint32(windows.FILE_TRAVERSE | windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE)
		share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE)
		if leaf && !directory {
			opts |= windows.FILE_NON_DIRECTORY_FILE
			access = windows.FILE_GENERIC_READ
			share = windows.FILE_SHARE_READ
		} else {
			opts |= windows.FILE_DIRECTORY_FILE
		}
		if leaf {
			access |= windows.READ_CONTROL
		}
		if err := windows.NtCreateFile(&h, access, &oa, &status, nil, 0, share, windows.FILE_OPEN, opts, 0, 0); err != nil {
			return 0, errWindowsPrivateInput
		}
		windows.CloseHandle(parent)
		parent = h
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
			(leaf && !directory && info.NumberOfLinks != 1) {
			return 0, errWindowsPrivateInput
		}
	}
	if typ, err := windows.GetFileType(parent); err != nil || typ != windows.FILE_TYPE_DISK {
		return 0, errWindowsPrivateInput
	}
	if err := validateWindowsPrivateACL(parent, directory, worker, workerDeny); err != nil {
		return 0, err
	}
	h := parent
	parent = 0
	return h, nil
}

func validateWindowsPrivateACL(h windows.Handle, directory bool, worker *windows.SID, workerDeny windows.ACCESS_MASK) error {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return errWindowsPrivateInput
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return errWindowsPrivateInput
	}
	sys, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return errWindowsPrivateInput
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return errWindowsPrivateInput
	}
	allowed := func(s *windows.SID) bool {
		return s != nil && (s.Equals(user.User.Sid) || s.Equals(sys) || s.Equals(admins))
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return errWindowsPrivateInput
	}
	owner, _, err := sd.Owner()
	if err != nil || !allowed(owner) {
		return errWindowsPrivateInput
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount == 0 {
		return errWindowsPrivateInput
	}
	if directory {
		control, _, err := sd.Control()
		if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
			return errWindowsPrivateInput
		}
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil || ace == nil {
			return errWindowsPrivateInput
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			if ace.Header.AceSize < 16 {
				return errWindowsPrivateInput
			}
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if allowed(sid) {
				continue
			}
			if worker == nil || !worker.Equals(sid) || ace.Mask&workerDeny != 0 {
				return errWindowsPrivateInput
			}
		default:
			// Reject more complex callback/object/conditional ACEs rather than
			// assuming our simple allowlist is an effective-access calculation.
			return errWindowsPrivateInput
		}
	}
	return nil
}

func readWindowsPrivateInput(path string, maximum int) ([]byte, error) {
	if maximum <= 0 || maximum > 1<<20 {
		return nil, fmt.Errorf("invalid Windows private input bound")
	}
	h, err := openWindowsProtectedPath(path, false)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), filepath.Base(path))
	if f == nil {
		windows.CloseHandle(h)
		return nil, errWindowsPrivateInput
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(maximum)+1))
	if err != nil || len(data) > maximum {
		return nil, fmt.Errorf("cannot read bounded Windows Runner input")
	}
	return data, nil
}

// separatelyOwnedWindowsWorker is a necessary identity check, not executor
// admission. The launcher still needs a separately authenticated primary
// token and a verified, narrowly ACL'd workspace/process boundary.
func separatelyOwnedWindowsWorker(supervisor, worker windows.Token) error {
	supervisorUser, err := supervisor.GetTokenUser()
	if err != nil {
		return err
	}
	workerUser, err := worker.GetTokenUser()
	if err != nil {
		return err
	}
	if supervisorUser.User.Sid.Equals(workerUser.User.Sid) || worker.IsElevated() {
		return errors.New("Windows workload requires a separate unprivileged account")
	}
	for _, kind := range []windows.WELL_KNOWN_SID_TYPE{windows.WinLocalSystemSid, windows.WinLocalServiceSid, windows.WinNetworkServiceSid} {
		sid, err := windows.CreateWellKnownSid(kind)
		if err != nil {
			return err
		}
		if sid.Equals(workerUser.User.Sid) {
			return errors.New("Windows workload may not run as a built-in service account")
		}
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	groups, err := worker.GetTokenGroups()
	if err != nil {
		return err
	}
	for _, group := range groups.AllGroups() {
		// Also reject a filtered admin token where the group is deny-only.
		if admins.Equals(group.Sid) {
			return errors.New("Windows workload account may not belong to Administrators")
		}
	}
	return nil
}
