//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Earlier OpenAbstractions releases placed their own ComfyUI builds under the
// archive roots below. Those builds stay in place (ruling 2026-11-30
// comfy-install-finish, amendment 2026-12-01).

// oaBuildReceipt is Setup's install receipt at an installed version's root.
const oaBuildReceipt = ".oa-install.json"

// The roots Setup installed the build's versions in, under %LOCALAPPDATA%:
// the native archive root, one folder per version, and the portable root,
// one folder per install identity and version (product RetainedArchiveLayout).
var (
	oaBuildNativeRoot   = filepath.Join("OA", "a", "cu")
	oaBuildPortableRoot = filepath.Join("OpenAbstractions", "apps")
)

type oaBuildFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type oaBuildReceiptRecord struct {
	Format          int           `json:"format"`
	ArtifactSHA256  string        `json:"artifact_sha256"`
	Version         string        `json:"version"`
	InstallIdentity string        `json:"install_identity"`
	Dirs            []string      `json:"dirs"`
	Files           []oaBuildFile `json:"files"`
}

var hex64 = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// oaBuildRoots lists the installed versions of the build under local: each
// a plain folder carrying the OpenAbstractions mark and Setup's receipt.
func oaBuildRoots(local string) []string {
	if local == "" {
		return nil
	}
	var roots []string
	native := filepath.Join(local, oaBuildNativeRoot)
	for _, entry := range entries(native) {
		roots = append(roots, filepath.Join(native, entry.Name()))
	}
	portable := filepath.Join(local, oaBuildPortableRoot)
	for _, identity := range entries(portable) {
		for _, version := range entries(filepath.Join(portable, identity.Name())) {
			root := filepath.Join(portable, identity.Name(), version.Name())
			// The portable root holds other packages too; only a ComfyUI is
			// the build's.
			if regularFile(filepath.Join(root, "ComfyUI", "main.py")) || regularFile(filepath.Join(root, "ComfyUI_windows_portable", "ComfyUI", "main.py")) {
				roots = append(roots, root)
			}
		}
	}
	var marked []string
	for _, root := range roots {
		// Every component from local down to the version folder is a plain
		// folder on a local fixed drive.
		if plainBelow(local, root) != nil {
			continue
		}
		if info, err := os.Lstat(root); err == nil && info.IsDir() && !reparse(root) &&
			regularFile(filepath.Join(root, "OA-PROVENANCE.json")) && regularFile(filepath.Join(root, oaBuildReceipt)) {
			marked = append(marked, root)
		}
	}
	return marked
}

// checkOABuildReceipt reads and checks the receipt at root: Setup's format
// 2, a version and install identity that name the folder it lies in, and
// safe relative member paths with their sizes and digests. Its result
// permits no change to the build.
func checkOABuildReceipt(local, root string) (oaBuildReceiptRecord, error) {
	file := filepath.Join(root, oaBuildReceipt)
	info, err := os.Lstat(file)
	if err != nil {
		return oaBuildReceiptRecord{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<20 {
		return oaBuildReceiptRecord{}, errors.New("the install receipt is not a regular file")
	}
	raw, err := readBounded(file, 16<<20)
	if err != nil {
		return oaBuildReceiptRecord{}, err
	}
	var receipt oaBuildReceiptRecord
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Format != 2 || !hex64.MatchString(receipt.ArtifactSHA256) ||
		receipt.Version == "" || receipt.InstallIdentity == "" {
		return oaBuildReceiptRecord{}, errors.New("the install receipt names no package")
	}
	// The receipt names the folder it lies in, as Setup's install path does.
	native := filepath.Join(local, oaBuildNativeRoot, receipt.Version)
	portable := filepath.Join(local, oaBuildPortableRoot, receipt.InstallIdentity, receipt.Version)
	if !strings.EqualFold(filepath.Clean(root), native) && !strings.EqualFold(filepath.Clean(root), portable) {
		return oaBuildReceiptRecord{}, errors.New("the install receipt names another folder")
	}
	for _, f := range receipt.Files {
		if !safeMember(f.Path) || strings.EqualFold(f.Path, oaBuildReceipt) || f.Size < 0 || !hex64.MatchString(f.SHA256) {
			return oaBuildReceiptRecord{}, errors.New("the install receipt is unsafe")
		}
	}
	for _, d := range receipt.Dirs {
		if !safeMember(d) {
			return oaBuildReceiptRecord{}, errors.New("the install receipt is unsafe")
		}
	}
	return receipt, nil
}

// safeMember is a clean relative slash path with no empty, dot, drive or
// stream part.
func safeMember(path string) bool {
	if path == "" || len(path) > 1024 || strings.ContainsAny(path, `\:*?"<>|`) || strings.HasPrefix(path, "/") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || strings.TrimRight(part, ". ") != part {
			return false
		}
	}
	return true
}
