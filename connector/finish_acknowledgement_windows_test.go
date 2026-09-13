//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/openabstractions/abstraction-identity/fileid"
)

// A second name for the record's lock, here a hard link to a file outside
// the folder, is refused; the held form takes no lock or record through it
// (CAS-HELD-LOCK).
func TestFinishAcknowledgementRefusesALinkAtItsLock(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	base := filepath.Join(root, "host")
	dir := integrationFolder(folders.Local)
	for _, d := range []string{base, dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(dir, finishAcknowledgementFile+".lock")); err != nil {
		t.Fatal(err)
	}
	steps := finishSteps{folders: folders}
	a, err := steps.finishAcknowledgement(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	defer a.release()
	if err := a.claim(t.Context()); !errors.Is(err, fileid.ErrLink) {
		t.Fatalf("a claim through a linked lock answered %v, want fileid.ErrLink", err)
	}
	if raw, err := os.ReadFile(outside); err != nil || string(raw) != "outside" {
		t.Fatalf("the outside file changed: %q %v", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, finishAcknowledgementFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a record was written: %v", err)
	}
}
