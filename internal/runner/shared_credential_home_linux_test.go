package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoSwapChecksExactTmpfsMount(t *testing.T) {
	const info = "11 1 0:1 / /x rw - tmpfs tmpfs rw,noswap\n12 1 0:2 / /y rw - tmpfs tmpfs rw\n13 1 0:3 / /z rw - ext4 fs rw,noswap\n"
	if !noSwapMount(info, 11) || noSwapMount(info, 12) || noSwapMount(info, 13) || noSwapMount(info, 1) {
		t.Fatal("accepted wrong mount or rejected exact noswap mount")
	}
}

func TestCredentialRootRejectsPersistentOrLinkedFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// This test deliberately uses a directory known not to be a provisioned
	// credential mount, even if TMPDIR is supplied by someone running tests.
	dir = filepath.Join(dir, "bad")
	if err := os.Mkdir(dir, 0750); err != nil {
		t.Fatal(err)
	}
	if err := validateCredentialRoot(dir); err == nil {
		t.Fatal("accepted group-accessible root")
	}
	link := filepath.Join(filepath.Dir(dir), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := validateCredentialRoot(link); err == nil {
		t.Fatal("accepted symlink root")
	}
}

func TestSharedCheckoutIsolatesStockCommandCredentialFromBuild(t *testing.T) {
	j := job{Branch: strings.Repeat("b", 32), Revision: strings.Repeat("c", 64)}
	c := Config{LoreURL: "lores://lore.example/project/app", SourceLabURL: "https://forge.example", LoreRepositoryID: strings.Repeat("a", 32)}
	root := t.TempDir()
	c.LoreBinary = filepath.Join(root, "fixture-lore")
	home, scratch := filepath.Join(root, "credentials"), filepath.Join(root, "workspace")
	for _, path := range []string{home, scratch} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	token := "fake-" + strings.Repeat("x", 64)
	cli := fmt.Sprintf(`#!/bin/sh
set -eu
shift 3
test "$HOME" = '%s'
case "$1" in
auth)
  test "$PWD" = "$HOME"
  test "$2" = login
  test "$3" = '%s'
  test "$LORE_TOKEN" = '%s'
  printf "auth state" > "$HOME/credential"
  ;;
clone)
  test "${LORE_TOKEN+x}" != x
  test -f "$HOME/credential"
  test "$2" = --revision
  test "$3" = '%s@%s'
  test "$4" = '%s'
  mkdir -p "$5/.lore"
  printf "source" > "$5/build"
  ;;
--json)
  test "${LORE_TOKEN+x}" != x
  printf '%%s\n' '{"tagName":"repositoryStatusRevision","data":{"Repository":"%s","Branch":"%s","Revision":"%s","RevisionLocal":"%s","RevisionStaged":"%s"}}' '{"tagName":"complete","data":{"Status":0}}'
  ;;
*) exit 99;;
esac
`, home, c.LoreURL, token, j.Branch, j.Revision, c.LoreURL, c.LoreRepositoryID, j.Branch, j.Revision, j.Revision, strings.Repeat("0", 64))
	if err := os.WriteFile(c.LoreBinary, []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	// Fixture exercises the native command boundary; it does not claim a
	// real stock checkout or bypass the runtime noswap check.
	checkout, err := checkOutWithHome(t.Context(), c, j, scratch, home, home, token)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{home, filepath.Join(checkout, ".lore")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("checkout left native auth state or metadata visible")
		}
	}
	if b, err := os.ReadFile(filepath.Join(checkout, "build")); err != nil || string(b) != "source" {
		t.Fatal("missing verified source")
	}
	for _, arg := range dockerBuildArgs(c, checkout, "fixture") {
		if strings.Contains(arg, token) || strings.Contains(arg, home) || strings.Contains(arg, "LORE_TOKEN=") {
			t.Fatal("docker args included checkout credential state")
		}
	}
}
