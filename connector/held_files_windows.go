//go:build windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	identity "github.com/openabstractions/abstraction-identity"
	"golang.org/x/sys/windows"
)

// The file rules of the helper's maintenance (security review of step 6,
// 2026-11-28): it reads and writes only on local fixed drives, refuses every
// link and junction on the way to a file it writes or deletes, and runs a
// connector only through a handle that keeps the file as it checked it.

var errNotLocal = errors.New("the folder is not on a local fixed drive")

// driveType is GetDriveType for a drive root such as C:\; tests replace it.
var driveType = func(root string) uint32 {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return windows.DRIVE_UNKNOWN
	}
	return windows.GetDriveType(p)
}

// localFixedPath is whether path is absolute on a lettered fixed drive: a
// UNC path, a \\?\ or \\.\ device path, a mapped network drive and a
// removable or optical drive are refused before anything opens them.
func localFixedPath(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' {
		return false
	}
	letter := volume[0] | 0x20
	if letter < 'a' || letter > 'z' {
		return false
	}
	return driveType(volume+`\`) == windows.DRIVE_FIXED
}

// plainBelow checks that folder is a plain folder on a local fixed drive and
// that every existing component from folder down to path, path included, is
// no link, junction or other reparse point. A component that does not exist
// yet ends the check: what follows it is created by the caller.
func plainBelow(folder, path string) error {
	folder, path = filepath.Clean(folder), filepath.Clean(path)
	if !localFixedPath(folder) || !localFixedPath(path) {
		return errNotLocal
	}
	rel, err := filepath.Rel(folder, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s is outside %s", path, folder)
	}
	check := func(component string) (bool, error) {
		info, err := os.Lstat(component)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&fs.ModeSymlink != 0 || reparse(component) {
			return false, fmt.Errorf("%s is a link or junction", component)
		}
		return true, nil
	}
	exists, err := check(folder)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%s is gone", folder)
	}
	if rel == "." {
		return nil
	}
	current := folder
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, part)
		exists, err := check(current)
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
	}
	return nil
}

// heldImage is a program file held open for reading with read sharing
// alone, so nobody writes, renames or deletes it while it is held, with the
// SHA-256 and the signature verdict of the held bytes.
type heldImage struct {
	file   *os.File
	path   string
	digest string
	code   identity.Code
}

// verifyHeld is the signature verdict of a held file (identity's file-code
// verdict); a file it cannot verify reads untrusted.
func verifyHeld(f *os.File) identity.Code {
	code, _, err := identity.VerifyHeldFile(f, nil)
	if err != nil {
		return identity.Code{}
	}
	return code
}

// openHeldFile opens the regular file at path without sharing writes or
// deletion, and verifies that the handle names that path.
func openHeldFile(path string) (*os.File, error) {
	return openHeldFileSharing(path, windows.FILE_SHARE_READ)
}

func openHeldFileSharing(path string, share uint32) (*os.File, error) {
	return openPackFileAccess(path, windows.GENERIC_READ, share)
}

var errRunningConnector = errors.New("ordinary running connector image required")

// runningConnector holds the file named by the current process through the
// operation that uses it. The loader's original path is corroboration only.
type runningConnector struct {
	file    *os.File
	path    string
	current func() (string, error)
}

// currentConnectorImage reads the image's present name from Windows, like
// the runtime's current-image watch. The loader's name can survive a move.
func currentConnectorImage() (string, error) {
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(windows.CurrentProcess(), 0, &buf[0], &n); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:n]), nil
}

func holdRunningConnector(launched string, current func() (string, error)) (*runningConnector, error) {
	name, err := current()
	if err != nil || !localFixedPath(name) || filepath.Clean(name) != name || !strings.EqualFold(name, launched) {
		return nil, errRunningConnector
	}
	f, err := openHeldFile(name)
	if err != nil {
		return nil, err
	}
	held := &runningConnector{file: f, path: name, current: current}
	if err := held.recheck(); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return held, nil
}

func (h *runningConnector) recheck() error {
	name, err := h.current()
	if err != nil || !strings.EqualFold(name, h.path) {
		return errRunningConnector
	}
	final, err := finalPath(windows.Handle(h.file.Fd()))
	if err != nil || !strings.EqualFold(final, h.path) {
		return errRunningConnector
	}
	return nil
}

// holdImage reads the digest and signature verdict through the held file.
func holdImage(path string, verify func(*os.File) identity.Code) (*heldImage, error) {
	path = filepath.Clean(path)
	f, err := openHeldFile(path)
	if err != nil {
		return nil, err
	}
	held, err := measureHeldImage(f, path, verify)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return held, nil
}

// measureHeldImage reads an existing hold. The caller still owns the file.
func measureHeldImage(f *os.File, path string, verify func(*os.File) identity.Code) (*heldImage, error) {
	held := &heldImage{file: f, path: path}
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return nil, err
	}
	held.digest = hex.EncodeToString(sum.Sum(nil))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	held.code = verify(f)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return held, nil
}

func (h *heldImage) Close() error {
	if h == nil || h.file == nil {
		return nil
	}
	err := h.file.Close()
	h.file = nil
	return err
}

// finalPath is the path a handle names, without the \\?\ prefix.
func finalPath(handle windows.Handle) (string, error) {
	buffer := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(handle, &buffer[0], uint32(len(buffer)), 0)
	if err != nil {
		return "", err
	}
	if int(n) >= len(buffer) {
		return "", errors.New("final path too long")
	}
	return strings.TrimPrefix(windows.UTF16ToString(buffer[:n]), `\\?\`), nil
}

// sameSigner is whether two verdicts name one embedded Authenticode signer
// Windows accepted.
func sameSigner(a, b identity.Code) bool {
	return a.Trusted && b.Trusted && !a.Catalog && !b.Catalog && a.Subject != "" && a.Subject == b.Subject && a.Issuer == b.Issuer
}

// stageBeside writes src to a new file in dir, created exclusively, and
// answers its path.
func stageBeside(dir, name string, src io.Reader) (string, error) {
	f, err := os.CreateTemp(dir, "."+name+".*.staged")
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, src); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// plainFileOrAbsent is nil when path is absent or a plain regular file.
func plainFileOrAbsent(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || reparse(path) {
		return fmt.Errorf("%s is not a plain file", path)
	}
	return nil
}
