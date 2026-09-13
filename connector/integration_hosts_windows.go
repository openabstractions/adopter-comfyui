//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-facade/go/programfiles"
	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/adopter-comfyui/connector/installations"
)

// Host discovery, ported from the Panel's Setup discovery
// (its extension host locator, other copies and passive discovery, with adopters/comfyui/extension.json's setup-host@1
// and discovery@1 facts). The helper publishes what it finds as the hosts
// context (integration_windows.go). Every read is bounded, a file of another
// shape finds nothing, and a folder off a local fixed drive is never opened.

// The ComfyUI copies the helper lists, at most maxHosts, and the portable
// folders the person added with host.add, at most maxAddedHosts.
const (
	maxHosts      = 32
	maxAddedHosts = 16
)

// discoveryLimit bounds one discovery; what it found by then is the answer.
const discoveryLimit = 10 * time.Second

// comfyHost is one ComfyUI copy on this computer: an entity of the hosts
// context.
type comfyHost struct {
	// ID is the entity id: "host-" and 16 hex digits of the folder's
	// SHA-256, from its lower-case clean spelling.
	ID string `json:"id"`
	// Kind is kindPortable, kindFolder, kindDesktop or kindComfyDesktop.
	Kind string `json:"kind"`
	// Base is the ComfyUI folder, the one holding custom_nodes.
	Base string `json:"folder"`
	// Connected is whether its custom_nodes holds the integration.
	Connected bool `json:"connected"`
	// Marked is kept on the wire. The connector does not list OA-placed copies.
	Marked bool `json:"marked"`
}

// hostFinder names the folders discovery reads. An empty field is skipped,
// so a test names fixture folders.
type hostFinder struct {
	// Folders are %LOCALAPPDATA% and %APPDATA%.
	Folders accountFolders
	// Profile is %USERPROFILE%; SystemDrive is the drive root, such as C:\.
	Profile, SystemDrive string
	// Added are the portable folders the person added (host.add).
	Added []string
	// Limit bounds discovery; zero is discoveryLimit.
	Limit time.Duration
}

// currentHostFinder is this account's finder with the added folders the
// helper keeps under local.
func currentHostFinder(folders accountFolders) hostFinder {
	f := hostFinder{Folders: folders, Profile: os.Getenv("USERPROFILE")}
	if f.Profile == "" {
		f.Profile, _ = os.UserHomeDir()
	}
	if drive := os.Getenv("SystemDrive"); drive != "" {
		f.SystemDrive = drive + `\`
	}
	f.Added = readAddedHosts(folders.Local)
	return f
}

// hostID is the entity id of the ComfyUI at base.
func hostID(base string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(base))))
	return "host-" + hex.EncodeToString(sum[:8])
}

// hostPresent is whether base is a ComfyUI folder: a folder on a local fixed
// drive with custom_nodes in it.
func hostPresent(base string) bool {
	if !localFixedPath(base) {
		return false
	}
	info, err := os.Stat(filepath.Join(base, "custom_nodes"))
	return err == nil && info.IsDir()
}

// hostConnector is the integration's connector in the ComfyUI at base.
func hostConnector(base string) string {
	return filepath.Join(base, "custom_nodes", nodeFolder, "comfyui-connector.exe")
}

// hostConnected is whether the ComfyUI at base holds the integration: its
// connector and the node pack's __init__.py.
func hostConnected(base string) bool {
	connector := hostConnector(base)
	return regularFile(connector) && regularFile(filepath.Join(filepath.Dir(connector), "__init__.py"))
}

// oaPlacedHost checks the fixed account roots independently of any receipt.
func oaPlacedHost(local, path string) (bool, error) {
	release, err := holdComfyPlacement(local, path)
	if errors.Is(err, errNotAComfyFolder) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, release()
}

// holdComfyPlacement keeps the chosen paths and the fixed account roots
// held through one effect. A missing root is observed afresh at each effect.
func holdComfyPlacement(local string, paths ...string) (func() error, error) {
	if !localFixedPath(local) {
		return nil, errNotLocal
	}
	var holds []*programfiles.Hold
	release := func() error {
		var err error
		for i := len(holds) - 1; i >= 0; i-- {
			err = errors.Join(err, holds[i].Release())
		}
		return err
	}
	fail := func(err error) (func() error, error) { return nil, errors.Join(err, release()) }
	for _, path := range paths {
		if !localFixedPath(path) {
			return fail(errNotLocal)
		}
		held, err := programfiles.HoldDirectory(path)
		if err != nil {
			return fail(err)
		}
		holds = append(holds, held)
	}
	for _, rel := range []string{oaBuildNativeRoot, oaBuildPortableRoot} {
		root := filepath.Join(local, rel)
		held, err := programfiles.HoldDirectory(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fail(err)
		}
		holds = append(holds, held)
		for _, path := range paths {
			inside, err := insidePlacedRoot(filepath.Clean(path), root)
			if err != nil {
				return fail(err)
			}
			if inside {
				return fail(errNotAComfyFolder)
			}
		}
	}
	return release, nil
}

func insidePlacedRoot(path, root string) (bool, error) {
	ctx := context.Background()
	options := fileid.Options{Links: fileid.RefuseLinks}
	want, err := fileid.Resolve(ctx, fileid.Self, root, options)
	if err != nil {
		return false, err
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		id, err := fileid.Resolve(ctx, fileid.Self, dir, options)
		if err != nil {
			return false, err
		}
		if id.Equal(want) {
			return true, nil
		}
		if filepath.Dir(dir) == dir {
			return false, nil
		}
	}
}

// comfyHostAt is the entity for a supported ComfyUI at base.
func comfyHostAt(kind, base, local string) (comfyHost, error) {
	custom, err := programfiles.HoldDirectory(filepath.Join(base, "custom_nodes"))
	if err != nil {
		return comfyHost{}, errNotAComfyFolder
	}
	defer custom.Release()
	if placed, err := oaPlacedHost(local, base); placed || err != nil {
		return comfyHost{}, errNotAComfyFolder
	}
	return comfyHost{ID: hostID(base), Kind: kind, Base: base, Connected: hostConnected(base)}, nil
}

// portableHost recognizes a portable ComfyUI's folder, or its ComfyUI
// folder, on a local fixed drive and answers the ComfyUI folder and its kind.
func portableHost(chosen string) (base, kind string, ok bool) {
	if !localFixedPath(chosen) {
		return "", "", false
	}
	chosen = filepath.Clean(chosen)
	root := ""
	switch {
	case hostPresent(filepath.Join(chosen, "ComfyUI")):
		base, root = filepath.Join(chosen, "ComfyUI"), chosen
	case hostPresent(chosen):
		base, root = chosen, filepath.Dir(chosen)
	default:
		return "", "", false
	}
	if regularFile(filepath.Join(root, "python_embeded", "python.exe")) {
		return base, kindPortable, true
	}
	return base, kindFolder, true
}

// usualPortables lists usual unpack and checkout locations. The same host
// admission check applies to these and to the other discovery sources.
func (f hostFinder) usualPortables() []string {
	var parents []string
	if f.Profile != "" {
		parents = append(parents, f.Profile, filepath.Join(f.Profile, "Desktop"),
			filepath.Join(f.Profile, "Downloads"), filepath.Join(f.Profile, "Documents"))
	}
	if f.SystemDrive != "" {
		parents = append(parents, f.SystemDrive)
	}
	var found []string
	for _, parent := range parents {
		if !localFixedPath(parent) {
			continue
		}
		for _, dir := range []string{filepath.Join(parent, "ComfyUI_windows_portable"), filepath.Join(parent, "ComfyUI")} {
			portable := regularFile(filepath.Join(dir, "ComfyUI", "main.py")) && regularFile(filepath.Join(dir, "python_embeded", "python.exe"))
			info, err := os.Stat(filepath.Join(dir, "comfy"))
			clone := regularFile(filepath.Join(dir, "main.py")) && err == nil && info.IsDir()
			if portable || clone {
				found = append(found, dir)
			}
		}
	}
	return found
}

// find lists the ComfyUI copies once each, compared by folder identity: the
// added and usual portable folders, ComfyUI Desktop's folder, and Comfy
// Desktop's installs from its installations.json, its settings and its
// install folder. An install installations.json lists as not installed yet
// hides the same folder found another way. Discovery ends at its limit with
// what it found.
func (f hostFinder) find() []comfyHost {
	limit := f.Limit
	if limit == 0 {
		limit = discoveryLimit
	}
	deadline := time.Now().Add(limit)
	late := func() bool { return time.Now().After(deadline) }
	var found []comfyHost
	admitted := map[string]bool{}
	add := func(kind, base string) {
		if len(found) == maxHosts || late() || !localFixedPath(base) {
			return
		}
		base = filepath.Clean(base)
		host, err := comfyHostAt(kind, base, f.Folders.Local)
		if err != nil {
			return
		}
		if key := folderKey(base); key != "" {
			if admitted[key] {
				return
			}
			admitted[key] = true
		}
		found = append(found, host)
	}
	for _, folder := range append(append([]string{}, f.Added...), f.usualPortables()...) {
		if late() {
			return found
		}
		if base, kind, ok := portableHost(folder); ok {
			add(kind, base)
		}
	}
	local, roaming := f.Folders.Local, f.Folders.Roaming
	if roaming != "" && !late() {
		// ComfyUI Desktop keeps one ComfyUI; its config names it.
		if base, ok := settingsHost(filepath.Join(roaming, "ComfyUI", "config.json"), "basePath", "base_path", "installPath"); ok {
			add(kindDesktop, base)
		}
	}
	pending := pendingHosts{names: map[string]bool{}, keys: map[string]bool{}}
	if roaming != "" && !late() {
		for _, base := range comfyDesktopRecords(filepath.Join(roaming, "Comfy Desktop", "installations.json"), pending) {
			add(kindComfyDesktop, base)
		}
		for _, name := range []string{"config.json", "settings.json"} {
			if base, ok := settingsHost(filepath.Join(roaming, "Comfy Desktop", name), "basePath", "base_path", "installPath"); ok && !pending.contains(base) {
				add(kindComfyDesktop, base)
			}
		}
	}
	installs := filepath.Join(local, "Comfy-Desktop", "ComfyUI-Installs")
	if local != "" && localFixedPath(installs) {
		for _, entry := range entries(installs) {
			if late() {
				return found
			}
			if !entry.IsDir() {
				continue
			}
			for _, base := range []string{filepath.Join(installs, entry.Name()), filepath.Join(installs, entry.Name(), "ComfyUI")} {
				if hostPresent(base) {
					if !pending.contains(base) {
						add(kindComfyDesktop, base)
					}
					break
				}
			}
		}
	}
	return found
}

// folderKey identifies an existing folder by its file identity, "" when it
// cannot be read.
func folderKey(path string) string {
	id, err := fileid.Resolve(context.Background(), fileid.Self, path, fileid.Options{})
	if err != nil || !id.IsDir() {
		return ""
	}
	return id.Key()
}

// settingsHost is the first of keys in the settings file that names a
// ComfyUI folder on a local fixed drive.
func settingsHost(file string, keys ...string) (string, bool) {
	raw, err := readBounded(file, settingsLimit)
	if err != nil {
		return "", false
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal(raw, &settings) != nil {
		return "", false
	}
	for _, key := range keys {
		var base string
		if json.Unmarshal(settings[key], &base) == nil && base != "" && hostPresent(base) {
			return filepath.Clean(base), true
		}
	}
	return "", false
}

// pendingHosts are the folders of installs Comfy Desktop has not finished.
type pendingHosts struct {
	names, keys map[string]bool
}

func (p pendingHosts) contains(path string) bool {
	if p.names[strings.ToLower(filepath.Clean(path))] {
		return true
	}
	key := folderKey(path)
	return key != "" && p.keys[key]
}

// comfyDesktopRecords reads Comfy Desktop's installations.json: the ComfyUI
// folder of each local install with status "installed", and in pending the
// folders of the others. Comfy Cloud's and remote entries name no folder; a
// path off a local fixed drive is passed over unopened.
func comfyDesktopRecords(file string, pending pendingHosts) []string {
	records, err := installations.Read(file)
	if err != nil {
		return nil
	}
	var installed []string
	for i := range records {
		var entry struct {
			InstallPath string `json:"installPath"`
			SourceID    string `json:"sourceId"`
			Status      string `json:"status"`
			RemoteURL   string `json:"remoteUrl"`
		}
		if records.Decode(i, &entry) != nil || entry.SourceID == "cloud" || entry.RemoteURL != "" || !localFixedPath(entry.InstallPath) {
			continue
		}
		path := filepath.Clean(entry.InstallPath)
		if entry.Status != "installed" {
			for _, folder := range []string{path, filepath.Join(path, "ComfyUI")} {
				pending.names[strings.ToLower(folder)] = true
				if key := folderKey(folder); key != "" {
					pending.keys[key] = true
				}
			}
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			continue
		}
		for _, base := range []string{filepath.Join(path, "ComfyUI"), path} {
			if hostPresent(base) {
				installed = append(installed, base)
				break
			}
		}
	}
	return installed
}

// integrationFolder is the helper's own record folder under %LOCALAPPDATA%,
// beside the listening report.
func integrationFolder(local string) string {
	return filepath.Join(local, "OpenAbstractions", "ComfyUI", "integration")
}

// addedHostsFile keeps the portable folders the person added.
func addedHostsFile(local string) string {
	return filepath.Join(integrationFolder(local), "hosts.json")
}

const recordLimit = 64 << 10

// readAddedHosts reads the added folders; a record that cannot be read
// holds none, and a folder off a local fixed drive is left out.
func readAddedHosts(local string) []string {
	if local == "" {
		return nil
	}
	raw, err := readBounded(addedHostsFile(local), recordLimit)
	if err != nil {
		return nil
	}
	var record struct {
		Folders []string `json:"folders"`
	}
	if json.Unmarshal(raw, &record) != nil {
		return nil
	}
	var folders []string
	for _, folder := range record.Folders {
		if localFixedPath(folder) && len(folders) < maxAddedHosts {
			folders = append(folders, filepath.Clean(folder))
		}
	}
	return folders
}

var (
	errNotAComfyFolder = errors.New("this folder has no ComfyUI in it")
	errTooManyAdded    = errors.New("the helper keeps sixteen added folders")
)

// addHost records a portable folder the person chose and answers the
// ComfyUI it holds. A folder off a local fixed drive is refused unopened.
// Adding a folder twice changes nothing.
func addHost(local, folder string) (comfyHost, error) {
	if !localFixedPath(folder) {
		return comfyHost{}, errNotAComfyFolder
	}
	base, kind, ok := portableHost(folder)
	if !ok || local == "" {
		return comfyHost{}, errNotAComfyFolder
	}
	held, err := programfiles.HoldDirectory(base)
	if err != nil {
		return comfyHost{}, errNotAComfyFolder
	}
	defer held.Release()
	host, err := comfyHostAt(kind, base, local)
	if err != nil {
		return comfyHost{}, err
	}
	release, err := holdComfyPlacement(local, base)
	if err != nil {
		return comfyHost{}, errNotAComfyFolder
	}
	defer release()
	if err := os.MkdirAll(integrationFolder(local), 0o700); err != nil {
		return comfyHost{}, err
	}
	err = cas.ChangeLimit(addedHostsFile(local), recordLimit, func(current []byte) ([]byte, error) {
		var record struct {
			Folders []string `json:"folders"`
		}
		if len(current) != 0 && json.Unmarshal(current, &record) != nil {
			// A record of another shape is replaced by this choice.
			record.Folders = nil
		}
		for _, known := range record.Folders {
			if b, _, ok := portableHost(known); ok && sameFolder(b, base) {
				return current, nil
			}
		}
		if len(record.Folders) >= maxAddedHosts {
			return nil, errTooManyAdded
		}
		record.Folders = append(record.Folders, filepath.Clean(folder))
		return json.Marshal(record)
	})
	return host, err
}
