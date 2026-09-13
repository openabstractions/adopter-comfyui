//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// A started record that cannot be removed after its server ended returns the
// cause and stays on disk; a record of a later start stays without an error.
func TestRemoveStartedReportsAFailedRemoval(t *testing.T) {
	local := filepath.Join(t.TempDir(), "Local")
	if err := os.MkdirAll(startedFolder(local), 0o700); err != nil {
		t.Fatal(err)
	}
	rec := startedRecord{V: 1, Application: comfyApplication, Title: "ComfyUI",
		Processes: []startedProcess{{PID: 42, Created: "90"}}}
	if err := publishStarted(local, rec, func(int) (uint64, bool) { return 0, false }); err != nil {
		t.Fatal(err)
	}
	path, err := windows.UTF16PtrFromString(startedFile(local, comfyApplication))
	if err != nil {
		t.Fatal(err)
	}
	// An open handle without delete sharing makes the removal fail.
	held, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = removeStarted(local, rec)
	windows.CloseHandle(held)
	if err == nil {
		t.Fatal("a failed removal of the started record answered success")
	}
	if _, ok := readStarted(local, comfyApplication); !ok {
		t.Fatal("the started record is gone after a failed removal")
	}
	later := startedRecord{V: 1, Application: comfyApplication, Title: "ComfyUI",
		Processes: []startedProcess{{PID: 43, Created: "91"}}}
	if err := removeStarted(local, later); err != nil {
		t.Fatalf("a record of another start: %v", err)
	}
	if err := removeStarted(local, rec); err != nil {
		t.Fatalf("removal after the handle closed: %v", err)
	}
	if _, ok := readStarted(local, comfyApplication); ok {
		t.Fatal("the record stayed after a successful removal")
	}
}
