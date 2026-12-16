package runner

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsPrivateInput(t *testing.T) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	setACL := func(path, extra string) {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + user.User.Sid.String() + ")" + extra)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	parent := filepath.Join(root, "private-inputs")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	setACL(parent, "")
	state, err := openWindowsProtectedPath(parent, true)
	if err != nil {
		t.Fatal(err)
	}
	windows.CloseHandle(state)
	secret := filepath.Join(parent, "secret file")
	want := strings.Repeat("a", 32)
	if err := os.WriteFile(secret, []byte(want), 0600); err != nil {
		t.Fatal(err)
	}
	setACL(secret, "")
	if b, err := readWindowsPrivateInput(secret, 32); err != nil || string(b) != want {
		t.Fatalf("read private input: %q, %v", b, err)
	}
	if _, err := readWindowsPrivateInput(secret, 31); err == nil {
		t.Fatal("overflow was accepted")
	}
	link := filepath.Join(root, "alias")
	if err := os.Link(secret, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readWindowsPrivateInput(secret, 32); !errors.Is(err, errWindowsPrivateInput) {
		t.Fatalf("hardlink rejection: %v", err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	// Junctions need no unprivileged symlink enablement and exercise an
	// intermediate reparse component rather than the final name.
	cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", "alias", "private-inputs")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("create junction fixture: %v: %s", err, out)
	}
	defer os.Remove(link)
	if _, err := readWindowsPrivateInput(filepath.Join(link, "secret file"), 32); !errors.Is(err, errWindowsPrivateInput) {
		t.Fatalf("junction rejection: %v", err)
	}
	setACL(secret, "(A;;FR;;;WD)")
	if _, err := readWindowsPrivateInput(secret, 32); !errors.Is(err, errWindowsPrivateInput) {
		t.Fatalf("broader-reader rejection: %v", err)
	}
	setACL(parent, "(A;;FR;;;WD)")
	if _, err := openWindowsProtectedPath(parent, true); !errors.Is(err, errWindowsPrivateInput) {
		t.Fatalf("broader-reader state rejection: %v", err)
	}
	if err := separatelyOwnedWindowsWorker(token, token); err == nil {
		t.Fatal("same account was accepted")
	}
}
