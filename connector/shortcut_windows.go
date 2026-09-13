//go:build windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The Start-menu shortcut the ComfyUI installer writes, ported from the
// Panel's Setup ComfyUI shortcut and monitor/win/shortcut_windows.go. It starts OpenAbstractions' Panel with
// -open-app comfyui, the same owned launch the app page's Open uses. A
// shortcut of the same name that belongs to another program stays, and the
// installer takes the next name.

// startShortcut is one shell link: its program, arguments and tooltip.
type startShortcut struct {
	Target, Arguments, Description string
}

const (
	shortcutTitle       = "ComfyUI"
	shortcutArguments   = "-open-app comfyui"
	shortcutDescription = "ComfyUI with OpenAbstractions image tools"
	panelProgramName    = "Abstraction Panel.exe"
)

// shortcutNames are the names the installer may use, in order.
var shortcutNames = [2]string{shortcutTitle + ".lnk", shortcutTitle + " (OpenAbstractions).lnk"}

// Tests replace the shell link reader and writer.
var (
	readStartShortcut  = readShellLink
	writeStartShortcut = writeShellLink
)

// startMenuPrograms is the account's Start menu Programs folder.
func startMenuPrograms(roaming string) string {
	return filepath.Join(roaming, "Microsoft", "Windows", "Start Menu", "Programs")
}

// ensureShortcut keeps one shortcut to panel in menu: the exact one when it
// is there, else it writes the first name that is free or holds an earlier
// shortcut of its own.
func ensureShortcut(menu, panel string) (string, error) {
	want := startShortcut{Target: panel, Arguments: shortcutArguments, Description: shortcutDescription}
	free := ""
	for _, name := range shortcutNames {
		path := filepath.Join(menu, name)
		have, err := readStartShortcut(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if free == "" {
				free = path
			}
		case err != nil:
			// An unreadable file keeps its name.
		case strings.EqualFold(filepath.Clean(have.Target), filepath.Clean(want.Target)) && have.Arguments == want.Arguments && have.Description == want.Description:
			return path, nil
		case have.Arguments == want.Arguments && strings.EqualFold(filepath.Base(have.Target), panelProgramName):
			// The Panel's own shortcut for an earlier path or wording.
			if free == "" {
				free = path
			}
		}
	}
	if free == "" {
		return "", errors.New("the Start menu's ComfyUI shortcuts belong to other programs")
	}
	if err := os.MkdirAll(menu, 0o755); err != nil {
		return "", err
	}
	return free, writeStartShortcut(free, want)
}

type comProc uintptr

//go:uintptrescapes
func (p comProc) call(a ...uintptr) uintptr {
	r1, _, _ := syscall.SyscallN(uintptr(p), a...) // a COM method answers in r1
	return r1
}

type iUnknownVtbl struct {
	QueryInterface, AddRef, Release comProc
}

// IShellLinkW and IPersistFile slot order is the Windows SDK's
// ShObjIdl_core.h IShellLinkWVtbl and ObjIdl.h IPersistFileVtbl.
type shellLinkVtbl struct {
	iUnknownVtbl
	GetPath, GetIDList, SetIDList, GetDescription, SetDescription                  comProc
	GetWorkingDirectory, SetWorkingDirectory, GetArguments, SetArguments           comProc
	GetHotkey, SetHotkey, GetShowCmd, SetShowCmd, GetIconLocation, SetIconLocation comProc
	SetRelativePath, Resolve, SetPath                                              comProc
}
type shellLink struct{ vtbl *shellLinkVtbl }

type persistFileVtbl struct {
	iUnknownVtbl
	GetClassID, IsDirty, Load, Save, SaveCompleted, GetCurFile comProc
}
type persistFile struct{ vtbl *persistFileVtbl }

var (
	shellLinkClass     = windows.GUID{Data1: 0x00021401, Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	shellLinkInterface = windows.GUID{Data1: 0x000214f9, Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	persistFileIID     = windows.GUID{Data1: 0x0000010b, Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	coCreateInstance   = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
)

// withShellLink runs f on one locked thread in its own single-threaded
// apartment with a fresh ShellLink object and its IPersistFile.
func withShellLink(f func(link *shellLink, file *persistFile) error) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE); err != nil {
			done <- fmt.Errorf("CoInitializeEx: %w", err)
			return
		}
		defer windows.CoUninitialize()
		var link *shellLink
		hr, _, _ := coCreateInstance.Call(uintptr(unsafe.Pointer(&shellLinkClass)), 0, 1, uintptr(unsafe.Pointer(&shellLinkInterface)), uintptr(unsafe.Pointer(&link)))
		if int32(hr) < 0 || link == nil {
			done <- fmt.Errorf("the shell link object is unavailable: %#x", uint32(hr))
			return
		}
		self := uintptr(unsafe.Pointer(link))
		defer link.vtbl.Release.call(self)
		var file *persistFile
		if hr := link.vtbl.QueryInterface.call(self, uintptr(unsafe.Pointer(&persistFileIID)), uintptr(unsafe.Pointer(&file))); int32(hr) < 0 || file == nil {
			done <- fmt.Errorf("the shell link cannot be saved: %#x", uint32(hr))
			return
		}
		defer file.vtbl.Release.call(uintptr(unsafe.Pointer(file)))
		done <- f(link, file)
	}()
	return <-done
}

func checkedHR(hr uintptr, what string) error {
	if int32(hr) < 0 {
		return fmt.Errorf("%s: %#x", what, uint32(hr))
	}
	return nil
}

func wide(s string) *uint16 {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		p, _ = windows.UTF16PtrFromString("")
	}
	return p
}

// writeShellLink saves s as the shell link at path.
func writeShellLink(path string, s startShortcut) error {
	if s.Target == "" {
		return errors.New("a shortcut needs a target program")
	}
	return withShellLink(func(link *shellLink, file *persistFile) error {
		self := uintptr(unsafe.Pointer(link))
		if err := checkedHR(link.vtbl.SetPath.call(self, uintptr(unsafe.Pointer(wide(s.Target)))), "SetPath"); err != nil {
			return err
		}
		if err := checkedHR(link.vtbl.SetArguments.call(self, uintptr(unsafe.Pointer(wide(s.Arguments)))), "SetArguments"); err != nil {
			return err
		}
		if err := checkedHR(link.vtbl.SetDescription.call(self, uintptr(unsafe.Pointer(wide(s.Description)))), "SetDescription"); err != nil {
			return err
		}
		return checkedHR(file.vtbl.Save.call(uintptr(unsafe.Pointer(file)), uintptr(unsafe.Pointer(wide(path))), 1), "Save")
	})
}

// readShellLink reads the shell link at path; a missing file is the error
// os.Lstat returns for it.
func readShellLink(path string) (startShortcut, error) {
	if _, err := os.Lstat(path); err != nil {
		return startShortcut{}, err
	}
	var s startShortcut
	err := withShellLink(func(link *shellLink, file *persistFile) error {
		if err := checkedHR(file.vtbl.Load.call(uintptr(unsafe.Pointer(file)), uintptr(unsafe.Pointer(wide(path))), 0), "Load"); err != nil {
			return err
		}
		self := uintptr(unsafe.Pointer(link))
		buffer := make([]uint16, 4096)
		read := func(method comProc, what string, extra ...uintptr) (string, error) {
			clear(buffer)
			args := append([]uintptr{self, uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer))}, extra...)
			if err := checkedHR(method.call(args...), what); err != nil {
				return "", err
			}
			return windows.UTF16ToString(buffer), nil
		}
		var err error
		// SLGP_RAWPATH: the path as stored.
		if s.Target, err = read(link.vtbl.GetPath, "GetPath", 0, 4); err != nil {
			return err
		}
		if s.Arguments, err = read(link.vtbl.GetArguments, "GetArguments"); err != nil {
			return err
		}
		s.Description, err = read(link.vtbl.GetDescription, "GetDescription")
		return err
	})
	return s, err
}
