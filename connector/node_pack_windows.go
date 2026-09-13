//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-facade/go/programfiles"
	"github.com/openabstractions/abstraction-identity/fileid"
	"golang.org/x/sys/windows"
)

var errNodePackDiffers = errors.New("the node pack differs or could not be read")

type nodePackEffectError struct{ cause error }

func (e *nodePackEffectError) Error() string { return e.cause.Error() }
func (e *nodePackEffectError) Unwrap() error { return e.cause }

func packCancelled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func formatPlacementError(target string, err error) error {
	var effect *nodePackEffectError
	if packCancelled(err) && !errors.As(err, &effect) {
		return err
	}
	if errors.Is(err, errNodePackDiffers) {
		return fmt.Errorf("This ComfyUI has a different OpenAbstractions folder. Nothing was changed. Folder: %s: %w", target, err)
	}
	if errors.Is(err, errPackSpace) {
		return fmt.Errorf("The drive of %s has too little free space for the integration. Nothing was changed: %w", target, err)
	}
	var inUse *packInUseError
	if errors.As(err, &inUse) {
		return err
	}
	return fmt.Errorf("The integration could not be placed in %s. Some new files may remain: %w", target, err)
}

func connectPlacementRefusal(target string, err error) error {
	formatted := formatPlacementError(target, err)
	if packCancelled(err) {
		var effect *nodePackEffectError
		if !errors.As(err, &effect) {
			return err
		}
		return errors.Join(&refusal{refuseFiles.outcome, refuseFiles.reason, formatted.Error()}, formatted)
	}
	return &refusal{refuseFiles.outcome, refuseFiles.reason, formatted.Error()}
}

// packClass is what Finish does with one name (ruling 2026-12-06
// comfy-plugin-upgrade, section 3).
type packClass int

const (
	// packSame: the target bytes equal the new source. Kept.
	packSame packClass = iota
	// packMissing: the target is absent. Added with CreateExclusive.
	packMissing
	// packPlaced: the target equals the proof and differs from the source.
	// Replaced.
	packPlaced
	// packRetired: in the proof, absent from the source, and equal to the
	// proof. Moved to the generation folder.
	packRetired
	// packChanged: the target differs from the source and the proof, or is
	// absent from the proof. Kept and named.
	packChanged
)

type packFilePlan struct {
	nodePackMember
	digest  string
	size    int64
	missing bool
	folder  string
	class   packClass
	// key, old and oldSize are the target's file key, the proof's digest
	// and the target's size, for placed and retired files.
	key     string
	old     string
	oldSize int64
}

// packPlan is every name Finish classified before its first write.
type packPlan struct {
	items   []packFilePlan
	retired []packFilePlan
	kept    []string
}

// moves is whether the plan replaces or retires any file.
func (p *packPlan) moves() bool {
	if len(p.retired) != 0 {
		return true
	}
	for _, item := range p.items {
		if item.class == packPlaced {
			return true
		}
	}
	return false
}

// packPlacement is what one placement did: the names it kept because the
// person changed them, whether ComfyUI must restart to use the update, and a
// log line for a placed record it could not write.
type packPlacement struct {
	kept    []string
	restart bool
	note    string
}

// placeNodePack places the pack after checking every existing member. With a
// proof (placed.json) it replaces the files OA placed unchanged. The ordinary
// source and target parents stay held throughout the operation.
func placeNodePack(ctx context.Context, local, source, base string, members []nodePackMember, connectorDigest, version string) (packPlacement, error) {
	target := filepath.Join(base, "custom_nodes", nodeFolder)
	for _, root := range []string{source, filepath.Dir(target)} {
		if err := ordinaryPackPath(root); err != nil {
			return packPlacement{}, err
		}
		held, err := programfiles.HoldDirectory(root)
		if err != nil {
			return packPlacement{}, err
		}
		defer held.Release()
	}
	proof := readPackProof(ctx, local, base, target)
	plan, err := planNodePack(ctx, source, target, members, connectorDigest, proof)
	if err != nil {
		return packPlacement{}, err
	}
	if err := applyNodePack(ctx, local, source, target, plan); err != nil {
		// A stop part way records the files already replaced, so a newer
		// Finish still proves them (security review 2026-12-06, follow-up 1).
		if mergeErr := writeMergedProof(context.WithoutCancel(ctx), local, base, target, version, plan, proof); mergeErr != nil {
			err = errors.Join(err, fmt.Errorf("the placed files were not recorded: %w", mergeErr))
		}
		return packPlacement{}, err
	}
	result := packPlacement{kept: plan.kept, restart: plan.moves()}
	// The pack is placed. A record that cannot be written leaves the next
	// upgrade without proof, which refuses as question 115 does.
	note, err := writePackProof(ctx, local, base, target, version, plan)
	if err != nil {
		note = "the placed ComfyUI integration files were not recorded: " + err.Error()
		if mergeErr := writeMergedProof(context.WithoutCancel(ctx), local, base, target, version, plan, proof); mergeErr != nil {
			note += "; " + mergeErr.Error()
		}
	}
	result.note = note
	return result, nil
}

func applyNodePack(ctx context.Context, local, source, target string, plan *packPlan) (result error) {
	var dispatched bool
	defer func() {
		if dispatched && packCancelled(result) {
			result = &nodePackEffectError{result}
		}
	}()
	if err := checkPackSpace(target, plan); err != nil {
		return err
	}
	parent := filepath.Dir(target)
	root, err := packDirectoryKey(ctx, parent)
	if err != nil {
		return err
	}
	var generation *packGeneration
	if plan.moves() {
		dispatched = true
		generation, err = startPackGeneration(ctx, local, target, plan)
		if err != nil {
			return err
		}
		defer generation.release()
	}
	folders := map[string]string{parent: root}
	for _, item := range plan.items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := addPackMember(ctx, local, source, target, folders, item, &dispatched); err != nil {
			return err
		}
	}
	if generation != nil {
		for _, item := range packReplaceOrder(plan.items) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := generation.replace(ctx, local, source, target, folders, item); err != nil {
				return err
			}
		}
		for _, item := range plan.retired {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := generation.retire(ctx, local, source, target, item); err != nil {
				return err
			}
		}
	}
	for _, item := range plan.items {
		if item.class == packChanged {
			continue
		}
		path := filepath.Join(target, item.rel)
		missing, err := checkPackTarget(ctx, path, item)
		if err != nil {
			return fmt.Errorf("%s changed during placement: %w", path, err)
		}
		if missing {
			return fmt.Errorf("%s went missing during placement", path)
		}
		if item.dir {
			key, err := packDirectoryKey(ctx, path)
			if err != nil {
				return fmt.Errorf("checking %s after placement: %w", path, err)
			}
			if key != folders[path] {
				return fmt.Errorf("%s changed during placement", path)
			}
		}
	}
	return nil
}

func addPackMember(ctx context.Context, local, source, target string, folders map[string]string, item packFilePlan, dispatched *bool) error {
	to := filepath.Join(target, item.rel)
	parent := filepath.Dir(to)
	hold, err := programfiles.HoldDirectory(parent)
	if err != nil {
		return err
	}
	defer hold.Release()
	for dir := parent; ; dir = filepath.Dir(dir) {
		key, err := packDirectoryKey(ctx, dir)
		if err != nil {
			return fmt.Errorf("checking pack parent %s: %w", dir, err)
		}
		if key != folders[dir] {
			return fmt.Errorf("pack parent %s changed before placement", dir)
		}
		if dir == filepath.Dir(target) {
			break
		}
	}
	if !item.dir {
		if !item.missing {
			return nil
		}
		return copyPackFile(ctx, local, filepath.Join(source, item.rel), to, item, dispatched)
	}
	if item.missing {
		if err := makePackDirectory(ctx, local, source, to, dispatched); err != nil {
			return err
		}
	}
	key, err := packDirectoryKey(ctx, to)
	if err != nil {
		return err
	}
	if !item.missing && key != item.folder {
		return fmt.Errorf("pack directory %s changed before placement", to)
	}
	folders[to] = key
	return nil
}

// planNodePack classifies every source member and every name in the proof.
// A nil proof is no proof: any differing file refuses (question 115).
func planNodePack(ctx context.Context, source, target string, members []nodePackMember, connectorDigest string, proof map[string]string) (*packPlan, error) {
	plan := &packPlan{items: make([]packFilePlan, 0, len(members)+1)}
	plan.items = append(plan.items, packFilePlan{nodePackMember: nodePackMember{dir: true}})
	seen := map[string]bool{}
	remaining := int64(nodePackBytes)
	connectorSeen := false
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if member.rel == "" || filepath.IsAbs(member.rel) || !filepath.IsLocal(member.rel) {
			return nil, fmt.Errorf("unsafe pack member %q", member.rel)
		}
		for _, name := range strings.Split(member.rel, string(filepath.Separator)) {
			if err := fileid.SafeName(name); err != nil {
				return nil, err
			}
		}
		key := strings.ToUpper(member.rel)
		if seen[key] {
			return nil, fmt.Errorf("the pack names %q twice", member.rel)
		}
		seen[key] = true
		from := filepath.Join(source, member.rel)
		if err := ordinaryPackPath(from); err != nil {
			return nil, err
		}
		item := packFilePlan{nodePackMember: member}
		if member.dir {
			if err := checkPackDirectory(ctx, from); err != nil {
				return nil, err
			}
		} else {
			var err error
			item.digest, item.size, err = measurePackFile(ctx, from, remaining)
			if err != nil {
				return nil, err
			}
			remaining -= item.size
			if member.rel == connectorName {
				if item.digest != connectorDigest {
					return nil, errUntrustedImage
				}
				connectorSeen = true
			}
		}
		plan.items = append(plan.items, item)
	}
	if !connectorSeen {
		return nil, errUntrustedImage
	}
	if err := preflightPackTarget(ctx, target, plan, proof, seen); err != nil {
		return nil, err
	}
	return plan, nil
}

// connectorName is the connector's name at the pack root.
const connectorName = "comfyui-connector.exe"

func preflightPackTarget(ctx context.Context, target string, plan *packPlan, proof map[string]string, sourceNames map[string]bool) error {
	budget := int64(nodePackBytes)
	for pos, item := range plan.items {
		to := filepath.Join(target, item.rel)
		if err := ordinaryPackPath(to); err != nil {
			return err
		}
		if item.dir {
			missing, err := checkPackTarget(ctx, to, item)
			if err != nil {
				return targetPreflightError(to, err)
			}
			plan.items[pos].missing = missing
			if !missing {
				key, err := packDirectoryKey(ctx, to)
				if err != nil {
					return targetPreflightError(to, err)
				}
				plan.items[pos].folder = key
			}
			continue
		}
		found, err := measurePackTarget(ctx, to, budget)
		if err != nil {
			return targetPreflightError(to, err)
		}
		budget -= found.size
		rel := filepath.ToSlash(item.rel)
		switch {
		case found.missing:
			plan.items[pos].class, plan.items[pos].missing = packMissing, true
		case found.digest == item.digest && found.size == item.size:
			plan.items[pos].class = packSame
		case proof == nil:
			return targetPreflightError(to, errors.New("different file contents"))
		case proof[rel] != "" && proof[rel] == found.digest:
			plan.items[pos].class, plan.items[pos].key, plan.items[pos].old, plan.items[pos].oldSize = packPlaced, found.key, found.digest, found.size
		case strings.EqualFold(item.rel, connectorName):
			// Finish could not register a program it cannot name.
			return targetPreflightError(to, errors.New("the connector was changed"))
		default:
			plan.items[pos].class = packChanged
			plan.kept = append(plan.kept, rel)
		}
	}
	for _, rel := range slices.Sorted(maps.Keys(proof)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		native := filepath.FromSlash(rel)
		if sourceNames[strings.ToUpper(native)] {
			continue
		}
		to := filepath.Join(target, native)
		if err := ordinaryPackPath(to); err != nil {
			return err
		}
		found, err := measurePackTarget(ctx, to, budget)
		if err != nil {
			return targetPreflightError(to, err)
		}
		budget -= found.size
		switch {
		case found.missing:
		case found.digest == proof[rel]:
			plan.retired = append(plan.retired, packFilePlan{nodePackMember: nodePackMember{rel: native},
				class: packRetired, key: found.key, old: found.digest, oldSize: found.size})
		default:
			plan.kept = append(plan.kept, rel)
		}
	}
	if plan.moves() {
		if err := checkReplacedFolder(ctx, target); err != nil {
			return targetPreflightError(filepath.Join(target, replacedFolder), err)
		}
		// Every stage and aside name must be holdable before the first write.
		generation := strings.Repeat("0", 32)
		for _, item := range append(packReplaceOrder(plan.items), plan.retired...) {
			names := []string{filepath.Join(target, replacedFolder, generation, item.rel)}
			if item.class == packPlaced {
				names = append(names, filepath.Join(target, item.rel)+"."+generation+".staged")
			}
			for _, name := range names {
				if err := ordinaryPackPath(name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func targetPreflightError(path string, err error) error {
	if packCancelled(err) {
		return fmt.Errorf("checking %s: %w", path, err)
	}
	return fmt.Errorf("%w: %s: %v", errNodePackDiffers, path, err)
}

func checkPackTarget(ctx context.Context, path string, item packFilePlan) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if info.IsDir() != item.dir || reparse(path) {
		return false, errors.New("expected a plain pack member")
	}
	if item.dir {
		return false, checkPackDirectory(ctx, path)
	}
	digest, size, err := measurePackFile(ctx, path, item.size)
	if err == nil && (digest != item.digest || size != item.size) {
		err = errors.New("different file contents")
	}
	return false, err
}

// Raw Win32 opens and the current directory flush owner use ordinary paths.
// Refuse any spelling they cannot agree on before the first placement effect.
func ordinaryPackPath(path string) error {
	if !localFixedPath(path) || filepath.Clean(path) != path {
		return errNotLocal
	}
	name, err := windows.UTF16FromString(path)
	if err != nil || len(name) >= windows.MAX_PATH {
		return fmt.Errorf("pack path could not be held: %s", path)
	}
	tail := strings.TrimPrefix(path[len(filepath.VolumeName(path)):], string(filepath.Separator))
	if tail != "" {
		for _, component := range strings.Split(tail, string(filepath.Separator)) {
			if err := fileid.SafeName(component); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkPackDirectory(ctx context.Context, path string) error {
	_, err := packDirectoryKey(ctx, path)
	return err
}

func packDirectoryKey(ctx context.Context, path string) (string, error) {
	dir, err := fileid.Open(ctx, fileid.Self, path, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		return "", err
	}
	defer dir.Close()
	if !dir.FileID().IsDir() || !strings.EqualFold(dir.FileID().Path(), path) {
		return "", fmt.Errorf("pack directory %s did not resolve as written", path)
	}
	return dir.FileID().Key(), nil
}

func measurePackFile(ctx context.Context, path string, limit int64) (string, int64, error) {
	parent, err := programfiles.HoldDirectory(filepath.Dir(path))
	if err != nil {
		return "", 0, err
	}
	defer parent.Release()
	f, err := openHeldFile(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return packDigest(ctx, f, limit)
}

func packDigest(ctx context.Context, file io.Reader, limit int64) (string, int64, error) {
	sum := sha256.New()
	n, err := io.Copy(sum, io.LimitReader(packReader{ctx, file}, limit+1))
	if err != nil {
		return "", n, err
	}
	if n > limit {
		return "", n, errors.New("pack file is larger than expected")
	}
	return hex.EncodeToString(sum.Sum(nil)), n, nil
}

type packReader struct {
	ctx context.Context
	io.Reader
}

func (r packReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// makePackDirectory protects each ordinary ancestor from write or delete opens
// while os.Mkdir resolves the path. Child files use root-relative creation.
func makePackDirectory(ctx context.Context, local, source, path string, dispatched *bool) (result error) {
	var ancestors []string
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		ancestors = append(ancestors, dir)
		if filepath.Dir(dir) == dir {
			break
		}
	}
	for pos := len(ancestors) - 1; pos >= 0; pos-- {
		dir := ancestors[pos]
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := windows.UTF16PtrFromString(dir)
		if err != nil {
			return err
		}
		h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, windows.CloseHandle(h)) }()
		var info windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(h, &info); err != nil {
			return err
		}
		actual, err := finalPath(h)
		if err != nil {
			return err
		}
		if !strings.EqualFold(actual, dir) || info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
			info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return fmt.Errorf("pack parent %s could not be held", dir)
		}
	}
	release, err := holdComfyPlacement(local, source, filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, release()) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	*dispatched = true
	if err := os.Mkdir(path, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return checkPackDirectory(ctx, path)
}

func copyPackFile(ctx context.Context, local, from, to string, item packFilePlan, dispatched *bool) (result error) {
	source, err := programfiles.HoldDirectory(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer source.Release()
	in, err := openHeldFile(from)
	if err != nil {
		return err
	}
	defer in.Close()
	digest, n, err := packDigest(ctx, in, item.size)
	if err != nil {
		return fmt.Errorf("checking %s before placement: %w", from, err)
	}
	if digest != item.digest || n != item.size {
		return fmt.Errorf("%s changed before placement", from)
	}
	if _, err := in.Seek(0, io.SeekStart); err != nil {
		return err
	}
	parentPath := filepath.Dir(to)
	pathHold, err := programfiles.HoldDirectory(parentPath)
	if err != nil {
		return err
	}
	defer pathHold.Release()
	root, err := fileid.Open(ctx, fileid.Self, parentPath, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		return err
	}
	defer root.Close()
	if !root.FileID().IsDir() || !strings.EqualFold(root.FileID().Path(), parentPath) {
		return fmt.Errorf("pack parent %s did not resolve as written", parentPath)
	}
	release, err := holdComfyPlacement(local, filepath.Dir(from), parentPath)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, release()) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	*dispatched = true
	out, err := fileid.CreateExclusive(root, filepath.Base(to))
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, out.Close()) }()
	// Refuse deletion while writing through out, and verify this name still
	// identifies the exclusive create before any bytes are written.
	nameHold, err := openHeldFileSharing(to, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	if err != nil {
		return err
	}
	defer nameHold.Close()
	key, err := fileid.FileKeyOf(nameHold)
	if err != nil || key != out.FileID().Key() {
		return fmt.Errorf("%s changed after creation", to)
	}
	if n, err := io.Copy(out.File(), io.LimitReader(packReader{ctx, in}, item.size+1)); err != nil {
		return err
	} else if n != item.size {
		return fmt.Errorf("%s changed during placement", from)
	}
	if err := out.File().Sync(); err != nil {
		return err
	}
	if _, err := out.File().Seek(0, io.SeekStart); err != nil {
		return err
	}
	digest, n, err = packDigest(ctx, out.File(), item.size)
	if err != nil {
		return fmt.Errorf("verifying %s after writing: %w", to, err)
	}
	if digest != item.digest || n != item.size {
		return fmt.Errorf("%s could not be verified after writing", to)
	}
	parentID, err := fileid.Resolve(ctx, fileid.Self, parentPath, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil {
		return err
	}
	if !parentID.Equal(root.FileID()) {
		return fmt.Errorf("%s changed during placement", parentPath)
	}
	return cas.SyncDir(parentPath)
}
