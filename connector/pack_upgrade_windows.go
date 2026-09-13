//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	cas "github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-facade/go/programfiles"
	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-identity/noreplace"
	"golang.org/x/sys/windows"
)

// A newer plugin replaces its node pack file by file (architect ruling
// 2026-12-06 comfy-plugin-upgrade). A per-host placed.json proves which
// files OA placed unchanged. Each replaced or retired file moves by handle
// into <pack>\.oa-replaced\<generation>; OA deletes no file in the person's
// ComfyUI.

const (
	placedRecord   = "placed.json"
	replacedFolder = ".oa-replaced"
	// generationLimit bounds one generation record: a few hundred bytes for
	// each of at most nodePackFiles files.
	generationLimit = 8 << 20
)

var (
	errPackSpace  = errors.New("not enough free space on the ComfyUI drive")
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// packInUseError is a pack file another program holds without delete
// sharing. That file and every later one keep their old bytes.
type packInUseError struct {
	path  string
	cause error
}

func (e *packInUseError) Error() string {
	return "Some files were updated. Close ComfyUI and connect it again. In use: " + e.path
}
func (e *packInUseError) Unwrap() error { return e.cause }

// packStepDone runs after each step of a replacement; tests stop there.
var packStepDone = func(string) error { return nil }

// packProof is placed.json, the proof of the pack files OA placed in one
// host.
type packProof struct {
	Node    string            `json:"node"`
	Folder  string            `json:"folder"`
	Version string            `json:"version"`
	Files   map[string]string `json:"files"`
	// Kept names the files the person changed, which the last placement
	// kept. Setup reads it.
	Kept []string `json:"kept,omitempty"`
}

// packGenerationRecord is replaced\<generation>.json: every file one update
// planned to move aside, written before the first move.
type packGenerationRecord struct {
	Generation string               `json:"generation"`
	Node       string               `json:"node"`
	Files      []packGenerationFile `json:"files"`
}

type packGenerationFile struct {
	Rel    string `json:"rel"`
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
}

func hostRecordFolder(local, base string) string {
	return filepath.Join(integrationFolder(local), hostID(base))
}

// readPackProof answers the proof's files for target, or nil for no proof:
// a record that is absent, unreadable, of another shape, for another node,
// or for a folder the person replaced.
func readPackProof(ctx context.Context, local, base, target string) map[string]string {
	dir := hostRecordFolder(local, base)
	if !localFixedPath(dir) {
		return nil
	}
	folder, err := programfiles.HoldDirectory(dir)
	if err != nil {
		return nil
	}
	defer folder.Release()
	held, err := folder.Handle(ctx)
	if err != nil {
		return nil
	}
	defer held.Close()
	if !strings.EqualFold(held.FileID().Path(), dir) {
		return nil
	}
	raw, err := cas.ReadLimitAt(ctx, held, placedRecord, recordLimit)
	if err != nil || raw == nil {
		return nil
	}
	var proof packProof
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&proof) != nil || decoder.More() || proof.Files == nil || !strings.EqualFold(proof.Node, target) {
		return nil
	}
	key, err := packDirectoryKey(ctx, target)
	if err != nil || key != proof.Folder {
		return nil
	}
	for rel, digest := range proof.Files {
		if !proofName(rel) || !digestPattern.MatchString(digest) {
			return nil
		}
	}
	return proof.Files
}

// proofName is a pack member name a proof may list: forward slashes, every
// component safe, outside the generated and replaced folders.
func proofName(rel string) bool {
	if rel == "" || strings.Contains(rel, `\`) {
		return false
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if fileid.SafeName(part) != nil {
			return false
		}
	}
	first := parts[0]
	return !generatedNodeFolders[first] && !strings.EqualFold(first, replacedFolder) && !strings.HasSuffix(parts[len(parts)-1], ".staged")
}

// writePackProof measures the placed pack and records every file whose
// target equals its source. A record over its bound is not written; the
// note says so.
func writePackProof(ctx context.Context, local, base, target, version string, plan *packPlan) (string, error) {
	key, err := packDirectoryKey(ctx, target)
	if err != nil {
		return "", err
	}
	proof := packProof{Node: target, Folder: key, Version: version, Files: map[string]string{}, Kept: plan.kept}
	for _, item := range plan.items {
		if item.dir || item.class == packChanged {
			continue
		}
		digest, size, err := measurePackFile(ctx, filepath.Join(target, item.rel), item.size)
		if err != nil {
			return "", err
		}
		if digest == item.digest && size == item.size {
			proof.Files[filepath.ToSlash(item.rel)] = digest
		}
	}
	raw, err := json.Marshal(proof)
	if err != nil {
		return "", err
	}
	if len(raw) > recordLimit {
		return "the placed ComfyUI integration files exceed the record's bound; no proof was written for " + target, nil
	}
	return "", writeHostRecord(ctx, local, hostRecordFolder(local, base), placedRecord, recordLimit, raw)
}

// writeMergedProof records, after a placement stopped part way, every pack
// name whose target equals its new source or the old proof's digest. Each
// listed digest is still OA bytes. Names the person changed stay out.
func writeMergedProof(ctx context.Context, local, base, target, version string, plan *packPlan, old map[string]string) error {
	key, err := packDirectoryKey(ctx, target)
	if err != nil {
		return err
	}
	proof := packProof{Node: target, Folder: key, Version: version, Files: map[string]string{}, Kept: plan.kept}
	sources := map[string]string{}
	for _, item := range plan.items {
		if !item.dir && item.class != packChanged {
			sources[filepath.ToSlash(item.rel)] = item.digest
		}
	}
	names := maps.Clone(sources)
	for rel, digest := range old {
		if _, ok := names[rel]; !ok {
			names[rel] = digest
		}
	}
	budget := int64(nodePackBytes)
	for _, rel := range slices.Sorted(maps.Keys(names)) {
		path := filepath.Join(target, filepath.FromSlash(rel))
		if ordinaryPackPath(path) != nil {
			continue
		}
		found, err := measurePackTarget(ctx, path, budget)
		if err != nil {
			return err
		}
		budget -= found.size
		if !found.missing && (found.digest == sources[rel] || found.digest == old[rel]) {
			proof.Files[rel] = found.digest
		}
	}
	raw, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	if len(raw) > recordLimit {
		return errors.New("the placed files exceed the record's bound")
	}
	return writeHostRecord(ctx, local, hostRecordFolder(local, base), placedRecord, recordLimit, raw)
}

// writeHostRecord replaces the record name in dir, a folder under the
// integration folder, while dir is held, and reads it back.
func writeHostRecord(ctx context.Context, local, dir, name string, limit int64, raw []byte) error {
	path := filepath.Join(dir, name)
	folder, err := holdFinishFolder(local, dir)
	if err != nil {
		return err
	}
	defer folder.Release()
	held, err := folder.Handle(ctx)
	if err != nil {
		return err
	}
	defer held.Close()
	if !strings.EqualFold(held.FileID().Path(), dir) {
		return fmt.Errorf("%s did not resolve as written", dir)
	}
	if err := cas.ReplaceLimit(path, limit, raw); err != nil {
		return err
	}
	back, err := cas.ReadLimitAt(ctx, held, name, limit)
	if err != nil {
		return err
	}
	if !bytes.Equal(back, raw) {
		return fmt.Errorf("%s changed after it was written", path)
	}
	return nil
}

// packTarget is one target file as the plan found it.
type packTarget struct {
	missing bool
	digest  string
	size    int64
	key     string
}

// measurePackTarget reads a target file's digest, size and key through one
// hold. A folder, link or reparse point where a file belongs is an error.
func measurePackTarget(ctx context.Context, path string, limit int64) (packTarget, error) {
	if err := ctx.Err(); err != nil {
		return packTarget{}, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return packTarget{missing: true}, nil
	}
	if err != nil {
		return packTarget{}, err
	}
	if info.IsDir() || reparse(path) {
		return packTarget{}, errors.New("expected a plain pack file")
	}
	parent, err := programfiles.HoldDirectory(filepath.Dir(path))
	if err != nil {
		return packTarget{}, err
	}
	defer parent.Release()
	f, err := openHeldFile(path)
	if err != nil {
		return packTarget{}, err
	}
	defer f.Close()
	key, err := fileid.FileKeyOf(f)
	if err != nil {
		return packTarget{}, err
	}
	digest, size, err := packDigest(ctx, f, limit)
	if err != nil {
		return packTarget{}, err
	}
	return packTarget{digest: digest, size: size, key: key}, nil
}

// checkPackSpace refuses before any write when the target volume lacks room
// for the new and replacing files.
func checkPackSpace(target string, plan *packPlan) error {
	var need uint64
	for _, item := range plan.items {
		if !item.dir && (item.class == packMissing || item.class == packPlaced) {
			need += uint64(item.size)
		}
	}
	if need == 0 {
		return nil
	}
	root, err := windows.UTF16PtrFromString(filepath.VolumeName(target) + `\`)
	if err != nil {
		return err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(root, &free, nil, nil); err != nil {
		return err
	}
	if free < need {
		return fmt.Errorf("%w: %d bytes needed, %d free", errPackSpace, need, free)
	}
	return nil
}

// checkReplacedFolder accepts an absent .oa-replaced or a plain folder.
func checkReplacedFolder(ctx context.Context, target string) error {
	path := filepath.Join(target, replacedFolder)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || reparse(path) {
		return fmt.Errorf("%s is not a plain folder", path)
	}
	return checkPackDirectory(ctx, path)
}

// packReplaceOrder is the placed files in pack order, with the root
// __init__.py and the connector last.
func packReplaceOrder(items []packFilePlan) []packFilePlan {
	var first, last []packFilePlan
	var connector []packFilePlan
	for _, item := range items {
		switch {
		case item.dir || item.class != packPlaced:
		case strings.EqualFold(item.rel, connectorName):
			connector = append(connector, item)
		case strings.EqualFold(item.rel, "__init__.py"):
			last = append(last, item)
		default:
			first = append(first, item)
		}
	}
	return append(append(first, last...), connector...)
}

// packGeneration is one update's folder for the files it moves aside, held
// so nobody renames or replaces it while the update runs.
type packGeneration struct {
	id    string
	dir   string
	keys  map[string]string
	holds []*programfiles.Hold
}

func (g *packGeneration) release() {
	for i := len(g.holds) - 1; i >= 0; i-- {
		_ = g.holds[i].Release()
	}
}

// startPackGeneration makes .oa-replaced (or accepts a plain one), makes a
// new generation folder, and writes and reads back the generation record.
func startPackGeneration(ctx context.Context, local, target string, plan *packPlan) (*packGeneration, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	g := &packGeneration{id: hex.EncodeToString(random[:]), keys: map[string]string{}}
	replaced := filepath.Join(target, replacedFolder)
	g.dir = filepath.Join(replaced, g.id)
	fail := func(err error) (*packGeneration, error) {
		g.release()
		return nil, err
	}
	targetHold, err := programfiles.HoldDirectory(target)
	if err != nil {
		return nil, err
	}
	g.holds = append(g.holds, targetHold)
	if err := checkReplacedFolder(ctx, target); err != nil {
		return fail(err)
	}
	if err := os.Mkdir(replaced, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return fail(err)
	}
	if err := checkReplacedFolder(ctx, target); err != nil {
		return fail(err)
	}
	replacedHold, err := programfiles.HoldDirectory(replaced)
	if err != nil {
		return fail(err)
	}
	g.holds = append(g.holds, replacedHold)
	if err := os.Mkdir(g.dir, 0o755); err != nil {
		return fail(err)
	}
	genHold, err := programfiles.HoldDirectory(g.dir)
	if err != nil {
		return fail(err)
	}
	g.holds = append(g.holds, genHold)
	record := packGenerationRecord{Generation: g.id, Node: target}
	for _, item := range append(packReplaceOrder(plan.items), plan.retired...) {
		record.Files = append(record.Files, packGenerationFile{Rel: filepath.ToSlash(item.rel), Key: item.key, SHA256: item.old})
		g.keys[strings.ToUpper(item.rel)] = item.key
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return fail(err)
	}
	if len(raw) > generationLimit {
		return fail(errors.New("the replaced files exceed the generation record's bound"))
	}
	records := filepath.Join(hostRecordFolder(local, filepath.Dir(filepath.Dir(target))), "replaced")
	if err := writeHostRecord(ctx, local, records, g.id+".json", generationLimit, raw); err != nil {
		return fail(err)
	}
	if err := packStepDone("generation"); err != nil {
		return fail(err)
	}
	return g, nil
}

// replace swaps one placed file for its new bytes (ruling section 3, steps
// 4.1 to 4.5).
func (g *packGeneration) replace(ctx context.Context, local, source, target string, folders map[string]string, item packFilePlan) (result error) {
	to := filepath.Join(target, item.rel)
	parent := filepath.Dir(to)
	parentHold, err := programfiles.HoldDirectory(parent)
	if err != nil {
		return err
	}
	defer parentHold.Release()
	if key, err := packDirectoryKey(ctx, parent); err != nil || key != folders[parent] {
		return fmt.Errorf("pack parent %s changed before replacement", parent)
	}
	// 4.1: stage and check the new bytes beside the target.
	stagePath := to + "." + g.id + ".staged"
	if err := ordinaryPackPath(stagePath); err != nil {
		return err
	}
	var dispatched bool
	if err := copyPackFile(ctx, local, filepath.Join(source, item.rel), stagePath, item, &dispatched); err != nil {
		return err
	}
	stage, stageKey, err := openPackMove(ctx, stagePath, item.digest, item.size)
	if err != nil {
		return fmt.Errorf("%s changed after staging: %w", stagePath, err)
	}
	defer stage.Close()
	if err := packStepDone("staged"); err != nil {
		return err
	}
	// 4.2 and 4.3: move the proven old file aside through its handle.
	old, err := g.moveAside(ctx, local, source, target, item)
	if err != nil {
		return err
	}
	defer old.Close()
	if err := packStepDone("moved aside"); err != nil {
		return err
	}
	// 4.4: the stage takes the freed name; if it can't, the old file returns.
	release, err := holdComfyPlacement(local, source, parent)
	if err != nil {
		return errors.Join(err, g.restore(old, to, item))
	}
	defer func() { result = errors.Join(result, release()) }()
	if err := noreplace.RenameHeldNew(stage, to); err != nil {
		return errors.Join(fmt.Errorf("%s could not take its name: %w", stagePath, err), g.restore(old, to, item))
	}
	if err := packStepDone("published"); err != nil {
		return err
	}
	// 4.5: the name resolves to the stage.
	id, err := fileid.Resolve(ctx, fileid.Self, to, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil || id.Key() != stageKey {
		return fmt.Errorf("%s does not name the new file after replacement", to)
	}
	if err := cas.SyncDir(parent); err != nil {
		return err
	}
	return packStepDone("resolved")
}

// restore moves the old file back to its free name after a failed publish.
// If that fails too, both files stay and the error names both.
func (g *packGeneration) restore(old *os.File, to string, item packFilePlan) error {
	if err := noreplace.RenameHeldNew(old, to); err != nil {
		return fmt.Errorf("the old file is at %s and the new file beside %s: %w", g.asidePath(item), to, err)
	}
	return nil
}

func (g *packGeneration) asidePath(item packFilePlan) string {
	return filepath.Join(g.dir, item.rel)
}

// retire moves a file the new pack drops into the generation folder.
func (g *packGeneration) retire(ctx context.Context, local, source, target string, item packFilePlan) error {
	old, err := g.moveAside(ctx, local, source, target, item)
	if err != nil {
		return err
	}
	return errors.Join(old.Close(), packStepDone("retired"))
}

// moveAside opens the target exactly, checks its key against the generation
// record and its digest against the proof, and moves it through that handle
// into the generation folder. The caller closes the answered handle.
func (g *packGeneration) moveAside(ctx context.Context, local, source, target string, item packFilePlan) (*os.File, error) {
	to := filepath.Join(target, item.rel)
	old, key, err := openPackMove(ctx, to, item.old, item.oldSize)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return nil, &packInUseError{path: to, cause: err}
	}
	if err != nil {
		return nil, fmt.Errorf("%s changed before replacement: %w", to, err)
	}
	if key != g.keys[strings.ToUpper(item.rel)] || key != item.key {
		return nil, errors.Join(fmt.Errorf("%s changed before replacement", to), old.Close())
	}
	if err := packStepDone("opened"); err != nil {
		return nil, errors.Join(err, old.Close())
	}
	aside := g.asidePath(item)
	asideParent, err := g.makeAsideFolder(ctx, filepath.Dir(aside))
	if err != nil {
		return nil, errors.Join(err, old.Close())
	}
	defer asideParent.Release()
	release, err := holdComfyPlacement(local, source, filepath.Dir(to), filepath.Dir(aside))
	if err != nil {
		return nil, errors.Join(err, old.Close())
	}
	err = noreplace.RenameHeldNew(old, aside)
	if err := errors.Join(err, release()); err != nil {
		return nil, errors.Join(err, old.Close())
	}
	if err := cas.SyncDir(filepath.Dir(aside)); err != nil {
		return nil, errors.Join(err, old.Close())
	}
	return old, nil
}

// makeAsideFolder makes the folders below the generation folder one at a
// time, refusing a link, and holds the last.
func (g *packGeneration) makeAsideFolder(ctx context.Context, dir string) (*programfiles.Hold, error) {
	rel, err := filepath.Rel(g.dir, dir)
	if err != nil || !filepath.IsLocal(rel) && rel != "." {
		return nil, fmt.Errorf("%s is outside the generation folder", dir)
	}
	current := g.dir
	if rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			hold, err := programfiles.HoldDirectory(current)
			if err != nil {
				return nil, err
			}
			current = filepath.Join(current, part)
			err = os.Mkdir(current, 0o755)
			_ = hold.Release()
			if err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, err
			}
			if err := checkPackDirectory(ctx, current); err != nil {
				return nil, err
			}
		}
	}
	return programfiles.HoldDirectory(current)
}

// openPackMove opens a pack file exactly with DELETE and read access,
// sharing read and delete only, refusing a link, and checks its digest and
// size through the handle. It answers the file's key.
func openPackMove(ctx context.Context, path, digest string, size int64) (*os.File, string, error) {
	f, err := openPackFileAccess(path, windows.DELETE|windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE)
	if err != nil {
		return nil, "", err
	}
	fail := func(err error) (*os.File, string, error) { return nil, "", errors.Join(err, f.Close()) }
	key, err := fileid.FileKeyOf(f)
	if err != nil {
		return fail(err)
	}
	id, err := fileid.Resolve(ctx, fileid.Self, path, fileid.Options{Links: fileid.RefuseLinks})
	if err != nil || id.Key() != key {
		return fail(fmt.Errorf("%s does not resolve to the opened file", path))
	}
	got, n, err := packDigest(ctx, f, size)
	if err != nil {
		return fail(err)
	}
	if got != digest || n != size {
		return fail(errors.New("different file contents"))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	return f, key, nil
}

// openPackFileAccess opens the regular file at path with access and share,
// and verifies that the handle names that path.
func openPackFileAccess(path string, access, share uint32) (*os.File, error) {
	path = filepath.Clean(path)
	if !localFixedPath(path) {
		return nil, errNotLocal
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), path)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return nil, errors.Join(fmt.Errorf("%s is not a plain file", path), f.Close())
	}
	if final, err := finalPath(handle); err != nil || !strings.EqualFold(final, path) {
		return nil, errors.Join(fmt.Errorf("%s names another file through a link", path), f.Close())
	}
	return f, nil
}

// keptLine is Setup's one line for the files the last placement in base
// kept, or "" when it kept none.
func keptLine(local, base string) string {
	raw, err := readBounded(filepath.Join(hostRecordFolder(local, base), placedRecord), recordLimit)
	if err != nil {
		return ""
	}
	var proof packProof
	if json.Unmarshal(raw, &proof) != nil || len(proof.Kept) == 0 ||
		!strings.EqualFold(proof.Node, filepath.Join(base, "custom_nodes", nodeFolder)) {
		return ""
	}
	names := proof.Kept
	more := ""
	if len(names) > 3 {
		more = fmt.Sprintf(" and %d more", len(names)-3)
		names = names[:3]
	}
	return "Your changed files were kept: " + strings.Join(names, ", ") + more
}
