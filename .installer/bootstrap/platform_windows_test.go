package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// %TEMP% and a launcher's folder can be 8.3 short names (C:\Users\RUNNER~1\...).
// The held package must still pass the ordinary-local-file check.
func TestHoldLocalAcceptsShortNamePath(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "oa-adopter-long-folder-name")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	long := filepath.Join(folder, "OpenAbstractions-Setup-0.9.0.exe")
	if err := os.WriteFile(long, []byte("package"), 0o600); err != nil {
		t.Fatal(err)
	}
	name, _ := syscall.UTF16PtrFromString(long)
	var buffer [32768]uint16
	size, _, err := kernel32.NewProc("GetShortPathNameW").Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
	if size == 0 || size >= uintptr(len(buffer)) {
		t.Fatalf("GetShortPathNameW: %v", err)
	}
	short := syscall.UTF16ToString(buffer[:size])
	if strings.EqualFold(short, long) {
		t.Skip("8.3 names are disabled on the temporary volume")
	}
	file, err := holdLocal(short)
	if err != nil {
		t.Fatalf("holdLocal(%s): %v", short, err)
	}
	defer file.Close()
	want, err := longPath(long)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(file.Name(), want) {
		t.Fatalf("held name = %s, want %s", file.Name(), want)
	}
	if err := os.Remove(long); err == nil {
		t.Fatal("the held package can be deleted")
	}
}
