package runner

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsQueueStatePersistsAcrossRestart(t *testing.T) {
	root := t.TempDir()
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	owner, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + owner.User.Sid.String() + ")")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(root, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	c := Config{StateDirectory: filepath.Clean(root), Trigger: "server_jobs"}
	q, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	j := job{ID: "b2c170ab-be06-471d-94d5-19cef4019051", Lease: "51d08f8f-7051-42e5-b620-2aa1226def72",
		Branch: strings.Repeat("a", 32), Revision: strings.Repeat("b", 64), Created: now, Updated: now, State: "queued"}
	if err := q.store(j); err != nil {
		_ = q.lock.Close()
		t.Fatal(err)
	}
	j.State, j.Result = "reported", "success"
	if err := q.store(j); err != nil {
		_ = q.lock.Close()
		t.Fatal(err)
	}
	if err := q.lock.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openQueue(c)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.lock.Close()
	if actual, ok := reopened.rows[j.key()]; !ok || actual.State != j.State || actual.Result != j.Result || len(reopened.rows) != 1 {
		t.Fatalf("failed to reopen the replaced queue record: %+v", actual)
	}
}
