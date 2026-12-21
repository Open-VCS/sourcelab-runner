package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestDedicatedWindowsChild(t *testing.T) {
	i := 0
	for i < len(os.Args) && os.Args[i] != "--" {
		i++
	}
	if i == len(os.Args) {
		return
	}
	if os.Getenv("SOURCELAB_WINDOWS_TEST_PASSWORD") != "" {
		os.Exit(31)
	}
	if _, err := os.ReadFile(os.Args[i+1]); !os.IsPermission(err) {
		os.Exit(32)
	}
	if len(os.Args) == i+3 {
		if raw, err := os.ReadFile("fixture.txt"); err != nil || string(raw) != "pinned fixture" {
			os.Exit(34)
		}
		switch os.Args[i+2] {
		case "build":
			if err := os.WriteFile("built.txt", []byte("stage one output"), 0600); err != nil {
				os.Exit(35)
			}
		case "test":
			if raw, err := os.ReadFile("built.txt"); err != nil || string(raw) != "stage one output" {
				os.Exit(36)
			}
		default:
			os.Exit(37)
		}
		fmt.Println("completed", os.Args[i+2])
		os.Exit(0)
	}
	if err := os.WriteFile("workload-proof", []byte("ok"), 0600); err != nil {
		os.Exit(33)
	}
	fmt.Println("separate Windows identity proved")
	os.Exit(0)
}

func TestDedicatedWindowsWorkload(t *testing.T) {
	username, password := os.Getenv("SOURCELAB_WINDOWS_TEST_WORKER"), os.Getenv("SOURCELAB_WINDOWS_TEST_PASSWORD")
	if username == "" && password == "" {
		t.Skip("requires opt-in disposable non-admin Windows workload identity and service launch privileges")
	}
	if username == "" || password == "" {
		t.Fatal("both fixture account inputs are required")
	}
	// Fixture provisioner supplies a disposable local account with batch logon
	// rights. Production token provisioning is not part of this prototype.
	user, err := windows.UTF16PtrFromString(username)
	if err != nil {
		t.Fatal(err)
	}
	domain, _ := windows.UTF16PtrFromString(".")
	pass, err := windows.UTF16FromString(password)
	if err != nil {
		t.Fatal(err)
	}
	var worker windows.Token
	call := windows.NewLazySystemDLL("advapi32.dll").NewProc("LogonUserW")
	ok, _, callErr := call.Call(uintptr(unsafe.Pointer(user)), uintptr(unsafe.Pointer(domain)), uintptr(unsafe.Pointer(&pass[0])), 4, 0, uintptr(unsafe.Pointer(&worker)))
	runtime.KeepAlive(pass)
	clear(pass)
	if ok == 0 {
		t.Fatal("fixture worker login failed:", callErr)
	}
	defer worker.Close()
	supervisor, err := windows.OpenCurrentProcessToken()
	if err != nil {
		t.Fatal(err)
	}
	defer supervisor.Close()
	owner, err := supervisor.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	consumer, err := worker.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	workspace := filepath.Join(fixture, "build space")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(fixture, "proof.exe")
	if err := os.WriteFile(exe, data, 0600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(fixture, "private-token")
	if err := os.WriteFile(secret, []byte("synthetic local-only token"), 0600); err != nil {
		t.Fatal(err)
	}
	setACL := func(path, extra string) {
		t.Helper()
		// New workspace files must inherit the supervisor grants as well
		// as the worker grant so the service can read the result.
		inherit := ""
		if path == workspace {
			inherit = "OICI"
		}
		grants := "(A;" + inherit + ";FA;;;SY)(A;" + inherit + ";FA;;;BA)(A;" + inherit + ";FA;;;" + owner.User.Sid.String() + ")"
		sd, err := windows.SecurityDescriptorFromString("D:P" + grants + extra)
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
	setACL(secret, "")
	sid := consumer.User.Sid.String()
	setACL(fixture, "(A;;0x1200a9;;;"+sid+")")
	setACL(exe, "(A;;0x1200a9;;;"+sid+")")
	setACL(workspace, "(A;OICI;0x1301bf;;;"+sid+")")
	var got bytes.Buffer
	args := []string{"-test.run=^TestDedicatedWindowsChild$", "--", secret}
	if err := runDedicatedWindowsWorkload(t.Context(), worker, exe, workspace, args, &got); err != nil {
		t.Fatalf("dedicated Windows child did not execute: %v; %s", err, got.String())
	}
	if !strings.Contains(got.String(), "separate Windows identity proved") {
		t.Fatal("child did not prove credential denial")
	}
	if raw, err := os.ReadFile(filepath.Join(workspace, "workload-proof")); err != nil || string(raw) != "ok" {
		t.Fatalf("workspace proof: %q, %v", raw, err)
	}
	t.Run("pinned Windows actions share only the private workspace", func(t *testing.T) {
		checkout := t.TempDir()
		const plan = "version: 1\nsteps: [[build], [test]]\n"
		for name, value := range map[string]string{".sourcelab-ci.yml": plan, "fixture.txt": "pinned fixture"} {
			if err := os.WriteFile(filepath.Join(checkout, name), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
		argv := func(action string) []string {
			return []string{exe, "-test.run=^TestDedicatedWindowsChild$", "--", secret, action}
		}
		cfg := Config{Executor: "windows-native", Trigger: serverJobsTrigger, RepositoryPipeline: true, Windows: &WindowsNativeConfig{WorkDirectory: fixture, CheckoutMiB: 1, Actions: map[string][]string{"build": argv("build"), "test": argv("test")}}}
		b := dedicatedWindowsBackend{worker: worker, limits: windowsWorkloadLimits{memoryMiB: 512, cpuRate: 10000}}
		j := job{PipelineProtocol: windowsPipelineProtocol, PipelineDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(plan))), Lease: "2dbb68b3-ac1b-4344-b0d2-bc15558e4a0f"}
		var output bytes.Buffer
		if err := b.build(t.Context(), cfg, j, checkout, &output); err != nil {
			t.Fatalf("pipeline failed: %v; %s", err, output.String())
		}
		if !strings.Contains(output.String(), "completed build") || !strings.Contains(output.String(), "completed test") {
			t.Fatal(output.String())
		}
		if _, err := os.Stat(b.work(cfg, j)); !os.IsNotExist(err) {
			t.Fatalf("completed workspace not cleaned: %v", err)
		}

		t.Run("cancel running stage and descendants before next action", func(t *testing.T) {
			cfg.Windows.Actions["build"] = []string{exe, "-test.run=^TestWindowsProcessHelper$", "--", "tree", "child.pid"}
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			jobCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			var trace bytes.Buffer
			go func() { done <- b.build(jobCtx, cfg, j, checkout, &trace) }()
			requireWindowsDescendantCleanup(t, ctx, filepath.Join(b.work(cfg, j), "child.pid"), done, cancel)
			if strings.Contains(trace.String(), "Windows action 2/2") {
				t.Fatal("dependent ran after cancellation")
			}
			if _, err := os.Stat(b.work(cfg, j)); !os.IsNotExist(err) {
				t.Fatalf("cancelled workspace not cleaned: %v", err)
			}
		})
	})
}
