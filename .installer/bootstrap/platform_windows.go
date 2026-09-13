package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// The bootstrap builds with the standard library only. Go's syscall package
// registers kernel32.dll as a system DLL and loads that exact name from
// System32. Other DLLs are named by their full System32 path, so a DLL planted
// beside the downloaded launcher is never loaded.
var (
	kernel32     = &syscall.LazyDLL{Name: "kernel32.dll"}
	getSystemDir = kernel32.NewProc("GetSystemDirectoryW")
	getFinalPath = kernel32.NewProc("GetFinalPathNameByHandleW")
	getLongPath  = kernel32.NewProc("GetLongPathNameW")
	getDriveType = kernel32.NewProc("GetDriveTypeW")
)

func message(title, text string, style uintptr) uintptr {
	system, err := systemDirectory()
	if err != nil {
		return 0
	}
	messageBox := (&syscall.LazyDLL{Name: filepath.Join(system, "user32.dll")}).NewProc("MessageBoxW")
	if messageBox.Find() != nil {
		return 0
	}
	caption, _ := syscall.UTF16PtrFromString(title)
	content, _ := syscall.UTF16PtrFromString(text)
	result, _, _ := messageBox.Call(0, uintptr(unsafe.Pointer(content)), uintptr(unsafe.Pointer(caption)), style)
	return result
}

func installedCore() (string, error) {
	keyPath, _ := syscall.UTF16PtrFromString("Software\\OpenAbstractions\\Abstraction")
	valueName, _ := syscall.UTF16PtrFromString("version")
	for _, hive := range []syscall.Handle{syscall.HKEY_LOCAL_MACHINE, syscall.HKEY_CURRENT_USER} {
		var key syscall.Handle
		err := syscall.RegOpenKeyEx(hive, keyPath, 0, syscall.KEY_QUERY_VALUE|syscall.KEY_WOW64_64KEY, &key)
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
			continue
		}
		if err != nil {
			return "", err
		}
		var data [256]uint16
		var kind uint32
		size := uint32(len(data) * 2)
		err = syscall.RegQueryValueEx(key, valueName, nil, &kind, (*byte)(unsafe.Pointer(&data[0])), &size)
		syscall.RegCloseKey(key)
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
			continue
		}
		if err != nil {
			return "", err
		}
		if kind != syscall.REG_SZ || size == 0 || size%2 != 0 {
			return "", errors.New("the installed core has an invalid registry version")
		}
		version := syscall.UTF16ToString(data[:size/2])
		if !versionShape.MatchString(version) {
			return "", errors.New("the installed core has an invalid registry version")
		}
		return version, nil
	}
	return "", nil
}

func systemDirectory() (string, error) {
	var buffer [syscall.MAX_PATH]uint16
	size, _, err := getSystemDir.Call(uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
	if size == 0 || size >= uintptr(len(buffer)) {
		return "", fmt.Errorf("locate Windows System32: %w", err)
	}
	return syscall.UTF16ToString(buffer[:size]), nil
}

// Keep the verified local file open without write or delete sharing until exit.
func holdVerified(path string, pin packagePin) (*os.File, error) {
	file, err := holdLocal(path)
	if err != nil {
		return nil, err
	}
	path = file.Name()
	if err := verifyBytes(file, pin); err != nil {
		file.Close()
		return nil, err
	}
	if err := verifySignature(path, pin); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// holdLocal opens an ordinary local file by its long path. %TEMP% and the
// launcher's own folder may use 8.3 short names; the final path is always long.
func holdLocal(path string) (*os.File, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if path, err = longPath(path); err != nil {
		return nil, err
	}
	filename, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(filename, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil,
		syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(handle), path)
	if err := verifyHeldPath(handle, path); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func longPath(path string) (string, error) {
	short, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	var buffer [32768]uint16
	size, _, err := getLongPath.Call(uintptr(unsafe.Pointer(short)), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
	if size == 0 || size >= uintptr(len(buffer)) {
		return "", fmt.Errorf("cannot identify the local package %s: %w", filepath.Base(path), err)
	}
	return syscall.UTF16ToString(buffer[:size]), nil
}

func verifyHeldPath(handle syscall.Handle, path string) error {
	var buffer [32768]uint16
	size, _, _ := getFinalPath.Call(uintptr(handle), uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)), 0)
	if size == 0 || size >= uintptr(len(buffer)) {
		return errors.New("cannot identify the downloaded local package")
	}
	resolved := strings.TrimPrefix(syscall.UTF16ToString(buffer[:size]), "\\\\?\\")
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' || !strings.EqualFold(resolved, path) {
		return errors.New("the downloaded package must be an ordinary local file")
	}
	root, _ := syscall.UTF16PtrFromString(volume + "\\")
	kind, _, _ := getDriveType.Call(uintptr(unsafe.Pointer(root)))
	if kind != 3 { // DRIVE_FIXED
		return errors.New("the downloaded package must be on a fixed local drive")
	}
	return nil
}

func powershell(ctx context.Context, script string, vars ...string) ([]byte, error) {
	system, err := systemDirectory()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"),
		"-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), vars...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return cmd.Output()
}

func verifySignature(path string, pin packagePin) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	const probe = "$ErrorActionPreference = 'Stop'\n" +
		"$s = Get-AuthenticodeSignature -LiteralPath $env:OA_ADOPTER_FILE\n" +
		"if ($s.Status -ne 'Valid' -or !$s.SignerCertificate) { exit 1 }\n" +
		"$sha = [Security.Cryptography.SHA256]::Create()\n" +
		"-join ($sha.ComputeHash($s.SignerCertificate.RawData) | ForEach-Object { $_.ToString('X2') })"
	out, err := powershell(ctx, probe, "OA_ADOPTER_FILE="+path)
	if err != nil || strings.TrimSpace(string(out)) != pin.Certificate {
		return fmt.Errorf("%s lacks the pinned valid Authenticode signer", pin.Name)
	}
	return nil
}

func runInstaller(file *os.File, msi bool) error {
	const launch = "$ErrorActionPreference = 'Stop'\n" +
		"$path = $env:OA_ADOPTER_FILE\n" +
		"if ($env:OA_ADOPTER_MSI -eq 'true') {\n" +
		"  $process = Start-Process -FilePath ([IO.Path]::Combine([Environment]::SystemDirectory, 'msiexec.exe')) -ArgumentList ('/i \"' + $path + '\"') -Wait -PassThru\n" +
		"} else {\n" +
		"  $process = Start-Process -FilePath $path -Verb RunAs -Wait -PassThru\n" +
		"}\n" +
		"[Console]::WriteLine($process.ExitCode)"
	out, err := powershell(context.Background(), launch, "OA_ADOPTER_FILE="+file.Name(), "OA_ADOPTER_MSI="+strconv.FormatBool(msi))
	if err != nil {
		return fmt.Errorf("%s did not launch or was cancelled", filepath.Base(file.Name()))
	}
	switch strings.TrimSpace(string(out)) {
	case "0":
		return nil
	case "1641", "3010":
		return errors.New("an installer requires a restart. Restart Windows, then reopen this installer")
	default:
		return fmt.Errorf("%s did not complete successfully (exit %s)", filepath.Base(file.Name()), strings.TrimSpace(string(out)))
	}
}
