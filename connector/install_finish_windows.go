//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openabstractions/abstraction-facade/go/programfiles"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-storage/go/layout"
)

// install-finish is the ComfyUI installer's last step, run as the person who
// installs (architect ruling 2026-11-28 adopters-declared-only 1.3). It
// connects the ComfyUI the person picked, or the only one found, and writes
// the Start-menu shortcut. The connector registers itself and the person
// keeps it. It records the picture setup request the owned host sends once
// the person has kept the connector (setup_request.go). The previous build stays available through Setup's Remove.

// installFinish is what one run did, written as one JSON line.
type installFinish struct {
	Host         string       `json:"host"`
	Registration registration `json:"registration"`
	Shortcut     string       `json:"shortcut,omitempty"`
	// Kept names the pack files the person changed, which stayed as they
	// were (ruling 2026-12-06 comfy-plugin-upgrade).
	Kept []string `json:"kept,omitempty"`
	// Restart is whether ComfyUI must restart to use the replaced files.
	Restart  bool     `json:"restart,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

// finishSteps are the effects install-finish uses; tests replace them.
type finishSteps struct {
	folders    accountFolders
	finder     hostFinder
	executable string
	version    string
	connect    bool
	verify     func(*os.File) identity.Code
	register   func(ctx context.Context, connector *heldImage) (registration, error)
	// panel is the Panel program the shortcut starts, "" when OpenAbstractions
	// is not installed.
	panel string
	log   func(string)
}

var (
	errChooseHost          = errors.New("more than one ComfyUI is on this computer; choose one with --host")
	errFinishSourceUnknown = errors.New("This installer couldn't confirm where its files are. Nothing was connected. Connect ComfyUI from OpenAbstractions.")
)

// runInstallFinish runs install-finish for the current account.
func runInstallFinish(ctx context.Context, args []string, out io.Writer) error {
	connect := len(args) > 0 && args[0] == "--connect"
	if connect {
		args = args[1:]
	}
	chosen := ""
	switch {
	case len(args) == 0 && !connect:
	case len(args) == 2 && args[0] == "--host" && filepath.IsAbs(args[1]):
		chosen = args[1]
	default:
		return errors.New("usage: comfyui-connector install-finish [--connect] [--host ABSOLUTE-FOLDER]")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	local, roaming, err := layout.WindowsAccountFolders(layout.Current())
	if err != nil {
		return err
	}
	folders := accountFolders{Local: local, Roaming: roaming}
	events := newNativeEvents()
	steps := finishSteps{folders: folders, finder: currentHostFinder(folders), executable: executable, version: buildVersion(), connect: connect,
		verify: verifyHeld, register: registerHeldConnector, log: func(line string) { events.log(nativeLevelInfo, line, nil) }}
	if tools, err := runtimeTools(); err == nil && regularFile(filepath.Join(tools, panelProgramName)) {
		steps.panel = filepath.Join(tools, panelProgramName)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	result, err := steps.run(ctx, chosen, currentConnectorImage)
	if err == nil {
		// The owned host sends it once the person keeps the connector.
		if recordErr := recordSetupRequest(setupRequestFile(local), setupRequestUse); recordErr != nil {
			steps.log("setup request: " + recordErr.Error())
		}
	}
	if encodeErr := json.NewEncoder(out).Encode(result); encodeErr != nil {
		return errors.Join(err, encodeErr)
	}
	return err
}

// pick is the ComfyUI install-finish connects: the folder the person chose,
// else the one whose node pack holds this connector (the installer placed it
// there), else the only one found.
func (s finishSteps) pick(chosen, executable string) (comfyHost, error) {
	if chosen != "" {
		base, kind, ok := portableHost(chosen)
		if !ok {
			if !hostPresent(chosen) {
				return comfyHost{}, errNotAComfyFolder
			}
			base, kind = filepath.Clean(chosen), kindFolder
		}
		selected, err := comfyHostAt(kind, base, s.folders.Local)
		if err != nil {
			return comfyHost{}, err
		}
		for _, host := range s.finder.find() {
			if sameFolder(host.Base, base) {
				return host, nil
			}
		}
		return selected, nil
	}
	if own, err := findInstall(executable, s.folders); err == nil && localFixedPath(own.Base) {
		return comfyHostAt(own.Kind, own.Base, s.folders.Local)
	}
	found := s.finder.find()
	switch len(found) {
	case 0:
		return comfyHost{}, errors.New("ComfyUI isn't on this computer")
	case 1:
		return found[0], nil
	}
	return comfyHost{}, errChooseHost
}

func packageNodeFolder(local string) string {
	return filepath.Join(local, "Programs", "OpenAbstractions", "extensions", "comfyui", nodeFolder)
}

// holdSource proves the exact folder around the running image. An alias of
// the package folder does not authorize placement.
func (s finishSteps) holdSource(ctx context.Context, executable, target string) (func() error, bool, error) {
	dir := filepath.Dir(executable)
	release, err := holdComfyPlacement(s.folders.Local, dir)
	if err != nil {
		return nil, false, errFinishSourceUnknown
	}
	known := false
	defer func() {
		if !known {
			release()
		}
	}()
	dirKey, err := packDirectoryKey(ctx, dir)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, errFinishSourceUnknown
	}

	fixed := packageNodeFolder(s.folders.Local)
	fromPackage := strings.EqualFold(dir, fixed)
	if fromPackage {
		fixedKey, err := packDirectoryKey(ctx, fixed)
		if err != nil || dirKey != fixedKey {
			return nil, false, errFinishSourceUnknown
		}
	} else {
		own, err := findInstall(executable, s.folders)
		if err != nil || !sameFolder(own.Node, target) {
			return nil, false, errFinishSourceUnknown
		}
		targetKey, err := packDirectoryKey(ctx, target)
		if err != nil || dirKey != targetKey {
			return nil, false, errFinishSourceUnknown
		}
	}

	known = true
	return release, fromPackage, nil
}

// run places a known package or registers the same-host image. Automatic
// Finish reserves registration before calling the connector.
func (s finishSteps) run(ctx context.Context, chosen string, current func() (string, error)) (installFinish, error) {
	var result installFinish
	fail := func(what string, err error) (installFinish, error) {
		line := err.Error()
		if what != "" {
			line = what + ": " + line
		}
		result.Problems = append(result.Problems, line)
		s.log(line)
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return fail("", err)
	}
	running, err := holdRunningConnector(s.executable, current)
	if err != nil {
		return fail("", errFinishSourceUnknown)
	}
	defer running.file.Close()
	host, err := s.pick(chosen, running.path)
	if err != nil {
		return fail("no ComfyUI was connected", err)
	}
	result.Host = host.Base
	target := filepath.Join(host.Base, "custom_nodes", nodeFolder)
	parent, err := holdComfyPlacement(s.folders.Local, filepath.Dir(target))
	if err != nil {
		return fail("ComfyUI was not connected", err)
	}
	defer parent()
	releaseSource, fromPackage, err := s.holdSource(ctx, running.path, target)
	if err != nil {
		return fail("", err)
	}
	defer releaseSource()
	source, err := measureHeldImage(running.file, running.path, s.verify)
	if err != nil || running.recheck() != nil {
		return fail("", errFinishSourceUnknown)
	}
	if s.connect && !fromPackage {
		return fail("", errFinishSourceUnknown)
	}
	var acknowledgement *finishAcknowledgement
	if !s.connect {
		acknowledgement, err = s.finishAcknowledgement(ctx, host.Base)
		if err != nil {
			return fail("", err)
		}
		defer acknowledgement.release()
		if acknowledgement.upgrade && !fromPackage {
			return fail("", errFinishAcknowledged)
		}
	}
	from := filepath.Dir(running.path)
	var members []nodePackMember
	if fromPackage {
		var placement packPlacement
		members, err = nodePackTree(ctx, from)
		if err == nil {
			if running.recheck() != nil {
				return fail("", errFinishSourceUnknown)
			}
			placement, err = placeNodePack(ctx, s.folders.Local, from, host.Base, members, source.digest, s.version)
		}
		if err != nil {
			return fail("", formatPlacementError(target, err))
		}
		if placement.note != "" {
			s.log(placement.note)
		}
		result.Kept, result.Restart = placement.kept, placement.restart
		members = withoutKept(members, placement.kept)
	}

	targetHold, err := programfiles.HoldDirectory(target)
	if err != nil {
		return fail("ComfyUI was not connected", err)
	}
	defer targetHold.Release()
	held, err := holdImage(hostConnector(host.Base), s.verify)
	if err != nil {
		return fail("ComfyUI was not connected", err)
	}
	defer held.Close()
	if held.digest != source.digest {
		return fail("ComfyUI was not connected", errUntrustedImage)
	}
	if !fromPackage {
		sourceKey, sourceErr := fileid.FileKeyOf(source.file)
		targetKey, targetErr := fileid.FileKeyOf(held.file)
		if sourceErr != nil || targetErr != nil || sourceKey != targetKey {
			return fail("", errFinishSourceUnknown)
		}
	}

	var files map[string]string
	var measureErr error
	if s.version != "" {
		files, measureErr = installedNodeDigests(ctx, from, members, held, fromPackage)
		if measureErr != nil && (fromPackage || ctx.Err() != nil) {
			return fail("the installed integration could not be checked", measureErr)
		}
	}
	release, err := holdComfyPlacement(s.folders.Local, from, target)
	if err != nil {
		return fail("ComfyUI did not register with OpenAbstractions", err)
	}
	if running.recheck() != nil {
		return fail("", errors.Join(errFinishSourceUnknown, release()))
	}
	if err := ctx.Err(); err != nil {
		return fail("ComfyUI did not register with OpenAbstractions", errors.Join(err, release()))
	}
	if acknowledgement != nil && !acknowledgement.upgrade {
		if err := acknowledgement.claim(ctx); err != nil {
			s.log("the ComfyUI Finish registration was not reserved: " + errors.Join(err, release()).Error())
			return fail("", errors.Join(errFinishAcknowledged, ctx.Err()))
		}
	}
	answer, err := s.register(ctx, held)
	recordApplied := acknowledgement != nil && !acknowledgement.upgrade && answer.Outcome == "applied"
	if err == nil && !recordApplied {
		result.Registration = answer
	}
	if err := errors.Join(err, release()); err != nil {
		return fail("ComfyUI did not register with OpenAbstractions", err)
	}
	if answer.Outcome != "applied" {
		return fail("ComfyUI did not register with OpenAbstractions", fmt.Errorf("%s %s", answer.Outcome, answer.Reason))
	}
	if recordApplied {
		if err := acknowledgement.complete(ctx); err != nil {
			s.log("the ComfyUI Finish acknowledgement was not written: " + err.Error())
			return fail("", errors.Join(errFinishAcknowledged, ctx.Err()))
		}
		result.Registration = answer
	}
	if err := ctx.Err(); err != nil {
		return fail("", err)
	}
	if measureErr != nil {
		return fail("the installed integration was not recorded", measureErr)
	}

	if s.version != "" {
		release, err := holdComfyPlacement(s.folders.Local, from, target)
		if err != nil {
			return fail("the installed integration was not recorded", err)
		}
		record := installedRecord{Node: target, Version: s.version, Connector: held.digest}
		if err := ctx.Err(); err != nil {
			return fail("the installed integration was not recorded", errors.Join(err, release()))
		}
		if err := errors.Join(writeInstalled(s.folders.Local, record, files), release()); err != nil {
			return fail("the installed integration was not recorded", err)
		}
	}
	if s.panel == "" {
		return fail("the Start menu shortcut was not written", errNoRuntime)
	}
	release, err = holdComfyPlacement(s.folders.Local, from, target)
	if err != nil {
		return fail("the Start menu shortcut was not written", err)
	}
	if err := ctx.Err(); err != nil {
		return fail("the Start menu shortcut was not written", errors.Join(err, release()))
	}
	path, err := ensureShortcut(startMenuPrograms(s.folders.Roaming), s.panel)
	if err := errors.Join(err, release()); err != nil {
		return fail("the Start menu shortcut was not written", err)
	}
	result.Shortcut = path
	return result, nil
}

// withoutKept drops the members the person changed, which keep bytes other
// than the source's.
func withoutKept(members []nodePackMember, kept []string) []nodePackMember {
	if len(kept) == 0 {
		return members
	}
	skip := make(map[string]bool, len(kept))
	for _, rel := range kept {
		skip[strings.ToUpper(filepath.FromSlash(rel))] = true
	}
	var out []nodePackMember
	for _, member := range members {
		if !skip[strings.ToUpper(member.rel)] {
			out = append(out, member)
		}
	}
	return out
}

// installedNodeDigests measures listed members of an in-place node folder.
// A transfer uses the copy's member list and confirms that each installed
// file still agrees with its source.
func installedNodeDigests(ctx context.Context, source string, members []nodePackMember, connector *heldImage, transferred bool) (map[string]string, error) {
	if !transferred {
		var err error
		members, err = nodePackTree(ctx, source)
		if err != nil {
			return nil, err
		}
	}
	connectorID, err := fileid.FileKeyOf(connector.file)
	if err != nil {
		return nil, err
	}
	connectorInfo, err := connector.file.Stat()
	if err != nil {
		return nil, err
	}
	remaining := int64(nodePackBytes) - connectorInfo.Size()
	if remaining < 0 {
		return nil, errors.New("the installed node pack is larger than its bounds")
	}
	base := filepath.Dir(connector.path)
	connectorName := filepath.Base(connector.path)
	files := make(map[string]string)
	for _, member := range members {
		if member.dir {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		namedConnector := strings.EqualFold(member.rel, connectorName)
		digest, size, err := installedMemberDigest(filepath.Join(base, member.rel), remaining, connectorID, namedConnector)
		if err != nil {
			return nil, err
		}
		if namedConnector {
			if files[connectorName] != "" {
				return nil, errors.New("the installed connector occurs more than once in the node pack")
			}
			files[connectorName] = connector.digest
			continue
		}
		if transferred {
			sourceDigest, _, err := heldNodeDigest(filepath.Join(source, member.rel), size)
			if err != nil {
				return nil, err
			}
			if sourceDigest != digest {
				return nil, fmt.Errorf("%s changed after the node pack transfer", member.rel)
			}
		}
		remaining -= size
		files[filepath.ToSlash(member.rel)] = digest
	}
	if files[connectorName] == "" {
		return nil, errors.New("the installed connector is outside the node pack")
	}
	return files, ctx.Err()
}

// installedMemberDigest accepts the connector leaf only for the exact held
// object, and refuses other leaves that alias that object.
func installedMemberDigest(path string, limit int64, connectorID string, namedConnector bool) (string, int64, error) {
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
	memberID, err := fileid.FileKeyOf(f)
	if err != nil {
		return "", 0, err
	}
	if namedConnector != (memberID == connectorID) {
		return "", 0, fmt.Errorf("%s aliases the installed connector name or file", filepath.Base(path))
	}
	if namedConnector {
		return "", 0, nil
	}
	return nodeFileDigest(f, limit)
}

func heldNodeDigest(path string, limit int64) (string, int64, error) {
	f, err := openHeldFile(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	return nodeFileDigest(f, limit)
}

func nodeFileDigest(f *os.File, limit int64) (string, int64, error) {
	sum := sha256.New()
	size, err := io.Copy(sum, io.LimitReader(f, limit+1))
	if err != nil {
		return "", 0, err
	}
	if size > limit {
		return "", 0, fmt.Errorf("%s exceeds the node pack's remaining byte bound", filepath.Base(f.Name()))
	}
	return hex.EncodeToString(sum.Sum(nil)), size, nil
}
