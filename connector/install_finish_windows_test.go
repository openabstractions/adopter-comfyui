//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/placetest"
)

// oaBuild lays out an installed version of the previous OpenAbstractions
// build of ComfyUI under local's native root, with Setup's receipt listing
// files, and answers its root.
func oaBuild(t *testing.T, local, version string, files map[string]string) string {
	t.Helper()
	root := filepath.Join(local, oaBuildNativeRoot, version)
	receipt := oaBuildReceiptRecord{Format: 2, ArtifactSHA256: digestOf("archive"), Version: version, InstallIdentity: "cu"}
	for rel, body := range files {
		writeFixture(t, filepath.Join(root, filepath.FromSlash(rel)), body)
		receipt.Files = append(receipt.Files, oaBuildFile{Path: rel, Size: int64(len(body)), SHA256: digestOf(body)})
	}
	writeFixture(t, filepath.Join(root, "OA-PROVENANCE.json"), "{}")
	receipt.Files = append(receipt.Files, oaBuildFile{Path: "OA-PROVENANCE.json", Size: 2, SHA256: digestOf("{}")})
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(root, oaBuildReceipt), string(raw))
	return root
}

func installedFiles(t *testing.T, local string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(installedFile(local))
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		Files map[string]string `json:"files"`
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt.Files
}

type archiveTreeEntry struct {
	Path      string
	Directory bool
	Contents  string
}

func archiveTreeSnapshot(t *testing.T, root string) []archiveTreeEntry {
	t.Helper()
	var tree []archiveTreeEntry
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if reparse(path) {
			return errors.New("the archive fixture contains a reparse point")
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		snapshot := archiveTreeEntry{Path: relative, Directory: entry.IsDir()}
		if !entry.IsDir() {
			if !entry.Type().IsRegular() {
				return errors.New("the archive fixture contains a non-regular file")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			snapshot.Contents = string(data)
		}
		tree = append(tree, snapshot)
		return nil
	})
	if err != nil {
		t.Fatalf("read archive fixture tree: %v", err)
	}
	return tree
}

// Finish leaves an older archive build byte for byte unchanged, markers and
// empty folders included, for a genuine, a forged and a moved receipt
// (ruling 2026-11-30 comfy-install-finish, amendment 2026-12-01).
func TestInstallFinishKeepsArchiveTreesUnchanged(t *testing.T) {
	for _, receipt := range []string{"valid fixture receipt", "forged receipt", "moved receipt"} {
		t.Run(receipt, func(t *testing.T) {
			root := privateTempDir(t)
			folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
			base := portableCopy(t, filepath.Join(root, "new-host"), "connector")
			archive := oaBuild(t, folders.Local, "0.7.2", map[string]string{
				"ComfyUI/main.py":            "server",
				"ComfyUI/user/settings.json": "default settings",
			})
			writeFixture(t, filepath.Join(archive, "ComfyUI", "user", "settings.json"), "the person's settings")
			writeFixture(t, filepath.Join(archive, "ComfyUI", "output", "picture.txt"), "the person's picture")
			if err := os.Mkdir(filepath.Join(archive, "empty"), 0o700); err != nil {
				t.Fatal(err)
			}
			switch receipt {
			case "forged receipt":
				name := filepath.Join(archive, oaBuildReceipt)
				var altered oaBuildReceiptRecord
				raw, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &altered); err != nil {
					t.Fatal(err)
				}
				// Well-formed same-account bytes still confer no cleanup authority.
				altered.ArtifactSHA256 = digestOf("another artifact")
				raw, err = json.Marshal(altered)
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, name, string(raw))
			case "moved receipt":
				moved := filepath.Join(filepath.Dir(archive), "0.7.3")
				if err := os.Rename(archive, moved); err != nil {
					t.Fatal(err)
				}
				archive = moved
			}
			if _, err := checkOABuildReceipt(folders.Local, archive); (err != nil) != (receipt == "moved receipt") {
				t.Fatalf("unexpected fixture receipt validation: %v", err)
			}
			before := archiveTreeSnapshot(t, archive)
			steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: hostConnector(base), version: "0.9.0",
				verify: verifyHeld,
				register: func(_ context.Context, connector *heldImage) (registration, error) {
					if connector.path != hostConnector(base) {
						t.Fatalf("Finish registered an unexpected fixture: %s", connector.path)
					}
					return registration{Outcome: "applied"}, nil
				},
				log: func(string) {}}
			result, err := steps.runFixture(t.Context(), "")
			if !errors.Is(err, errNoRuntime) || result.Host != base || result.Registration.Outcome != "applied" {
				t.Fatalf("Finish did not register the expected new host: %+v %v", result, err)
			}
			encoded, err := json.Marshal(result)
			if err != nil || strings.Contains(string(encoded), `"removed":`) {
				t.Fatalf("Finish reported a removal: %s %v", encoded, err)
			}
			if after := archiveTreeSnapshot(t, archive); !slices.Equal(before, after) {
				t.Fatalf("Finish changed the older archive tree: before %+v, after %+v", before, after)
			}
		})
	}
}

// install-finish connects the ComfyUI around the connector, records the
// installed integration, writes the Start menu shortcut to the Panel's
// -open-app comfyui and preserves the previous build; a shortcut of the same
// name that belongs to another program stays.
func TestInstallFinishConnectsWritesTheShortcutAndKeepsThePreviousBuild(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	base := portableCopy(t, filepath.Join(root, "one"), "connector")
	node := filepath.Dir(hostConnector(base))
	writeFixture(t, filepath.Join(node, "__pycache__", "cache.pyc"), "generated")
	previous := oaBuild(t, folders.Local, "0.7.2", map[string]string{"ComfyUI/main.py": "server"})
	menu := startMenuPrograms(folders.Roaming)
	shortcuts := map[string]startShortcut{filepath.Join(menu, "ComfyUI.lnk"): {Target: `C:\Other\comfy.exe`}}
	readStartShortcut = func(path string) (startShortcut, error) {
		if s, ok := shortcuts[path]; ok {
			return s, nil
		}
		return startShortcut{}, fs.ErrNotExist
	}
	writeStartShortcut = func(path string, s startShortcut) error { shortcuts[path] = s; return nil }
	t.Cleanup(func() { readStartShortcut, writeStartShortcut = readShellLink, writeShellLink })
	var registered []string
	steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: hostConnector(base), version: "0.9.0",
		verify: verifyHeld,
		register: func(_ context.Context, connector *heldImage) (registration, error) {
			registered = append(registered, connector.path)
			if err := os.Rename(connector.path, connector.path+".replacement"); err == nil {
				t.Fatal("the checked connector could be replaced during registration")
			}
			return registration{Outcome: "applied"}, nil
		},
		panel: filepath.Join(root, "tools", panelProgramName), log: func(line string) { t.Log(line) }}
	// The older direct Type82 action still invokes bare install-finish.
	result, err := steps.runFixture(context.Background(), "")
	if err != nil {
		t.Fatalf("install-finish: %v %+v", err, result)
	}
	if result.Host != base || !slices.Equal(registered, []string{hostConnector(base)}) {
		t.Fatalf("connected %s, registered %v", result.Host, registered)
	}
	second := filepath.Join(menu, "ComfyUI (OpenAbstractions).lnk")
	if result.Shortcut != second || shortcuts[second] != (startShortcut{Target: steps.panel, Arguments: "-open-app comfyui", Description: shortcutDescription}) {
		t.Fatalf("the shortcut %s: %+v", result.Shortcut, shortcuts)
	}
	if shortcuts[filepath.Join(menu, "ComfyUI.lnk")].Target != `C:\Other\comfy.exe` {
		t.Fatal("another program's shortcut changed")
	}
	for _, name := range []string{"ComfyUI/main.py", "OA-PROVENANCE.json", oaBuildReceipt} {
		if _, err := os.Stat(filepath.Join(previous, filepath.FromSlash(name))); err != nil {
			t.Fatalf("the previous build lost %s: %v", name, err)
		}
	}
	i, _ := fixtureIntegration(t, base, folders)
	installed, ok := i.installedSource()
	if !ok || installed.Version != "0.9.0" || installed.Node != node {
		t.Fatalf("the installed integration record %+v %v", installed, ok)
	}
	files := installedFiles(t, folders.Local)
	if len(files) != 2 || files["comfyui-connector.exe"] != digestOf("connector") || files["__init__.py"] != digestOf("# node pack") {
		t.Fatalf("the installed file digests: %+v", files)
	}
	if err := writeInstalled(folders.Local, installed, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := i.installedSource(); !ok {
		t.Fatal("the older integration record did not count")
	}
	// The record counts only while its connector is this image: another
	// unsigned image named by the record is not trusted.
	writeFixture(t, hostConnector(base), "a program someone planted")
	if err := writeInstalled(folders.Local, installedRecord{Node: filepath.Dir(hostConnector(base)), Version: "9.9.9", Connector: digestOf("a program someone planted")}, nil); err != nil {
		t.Fatal(err)
	}
	if installed, ok := i.installedSource(); ok {
		t.Fatalf("an untrusted installed record counts: %+v", installed)
	}
}

func TestInstallFinishAcknowledgesTheHeldHostOnce(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	source := filepath.Join(packageNodeFolder(folders.Local), "comfyui-connector.exe")
	writeFixture(t, source, "connector")
	writeFixture(t, filepath.Join(filepath.Dir(source), "__init__.py"), "# node pack")
	base := portableCopy(t, filepath.Join(root, "target"), "connector")
	readStartShortcut = func(string) (startShortcut, error) { return startShortcut{}, fs.ErrNotExist }
	writeStartShortcut = func(string, startShortcut) error { return nil }
	t.Cleanup(func() { readStartShortcut, writeStartShortcut = readShellLink, writeShellLink })
	registered := 0
	answer := registration{Outcome: "applied"}
	steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: source,
		version: "0.9.0", verify: verifyHeld, panel: filepath.Join(root, panelProgramName),
		register: func(_ context.Context, connector *heldImage) (registration, error) {
			if connector.path != hostConnector(base) {
				t.Fatalf("registered %s for %s", connector.path, base)
			}
			registered++
			return answer, nil
		}, log: func(line string) { t.Log(line) }}
	result, err := steps.runFixture(t.Context(), base)
	if err != nil || result.Registration.Outcome != "applied" || registered != 1 {
		t.Fatalf("first Finish %+v, %v, %d registrations", result, err, registered)
	}
	ack := filepath.Join(integrationFolder(folders.Local), finishAcknowledgementFile)
	before, err := os.ReadFile(ack)
	if err != nil {
		t.Fatal(err)
	}
	key, err := packDirectoryKey(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := finishAcknowledgedHosts(before)
	if err != nil || len(keys) != 1 || keys[key] != finishApplied {
		t.Fatalf("first acknowledgement %q, %v", before, err)
	}

	refused := func() {
		t.Helper()
		result, err := steps.runFixture(t.Context(), base)
		if !errors.Is(err, errFinishAcknowledged) || result.Registration.Outcome != "" || registered != 3 ||
			!slices.Equal(result.Problems, []string{"Connect ComfyUI from OpenAbstractions."}) {
			t.Fatalf("automatic Finish %+v, %v, %d registrations", result, err, registered)
		}
	}
	// The same folder with the registration this install recorded upgrades
	// (ruling 2026-12-06 comfy-plugin-upgrade); the record stays applied.
	for want, version := range []string{"0.9.0", "0.9.1"} {
		steps.version = version
		result, err := steps.runFixture(t.Context(), base)
		if err != nil || result.Registration.Outcome != "applied" || registered != want+2 {
			t.Fatalf("automatic upgrade %+v, %v, %d registrations", result, err, registered)
		}
	}
	moved := filepath.Join(filepath.Dir(base), "moved")
	if err := os.Rename(base, moved); err != nil {
		t.Fatal(err)
	}
	base = moved
	refused()
	steps.connect = true
	answer = registration{Outcome: "conflict", Reason: "identity"}
	result, err = steps.runFixture(t.Context(), base)
	if err == nil || result.Registration != answer || registered != 4 {
		t.Fatalf("explicit Connect conflict %+v, %v, %d registrations", result, err, registered)
	}
	answer = registration{Outcome: "applied"}
	result, err = steps.runFixture(t.Context(), base)
	if err != nil || result.Registration != answer || registered != 5 {
		t.Fatalf("explicit Connect %+v, %v, %d registrations", result, err, registered)
	}
	if after, err := os.ReadFile(ack); err != nil || string(after) != string(before) {
		t.Fatalf("Connect changed the acknowledgement %q, %v", after, err)
	}
	writeFixture(t, ack, "")
	steps.connect = false
	result, err = steps.runFixture(t.Context(), base)
	if !errors.Is(err, errFinishAcknowledged) || result.Registration.Outcome != "" || registered != 5 {
		t.Fatalf("an unreadable acknowledgement admitted automatic Finish: %+v, %v, %d registrations", result, err, registered)
	}
}

func TestInstallFinishClaimsOneAutomaticRegistrationPerHost(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	source := filepath.Join(packageNodeFolder(folders.Local), "comfyui-connector.exe")
	writeFixture(t, source, "connector")
	writeFixture(t, filepath.Join(filepath.Dir(source), "__init__.py"), "# node pack")
	base := portableCopy(t, filepath.Join(root, "target"), "connector")
	ack := filepath.Join(integrationFolder(folders.Local), finishAcknowledgementFile)
	ctx := t.Context()
	key, err := packDirectoryKey(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	prepared, release := make(chan struct{}, 2), make(chan struct{})
	var calls atomic.Int32
	steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders},
		register: func(context.Context, *heldImage) (registration, error) {
			calls.Add(1)
			raw, readErr := os.ReadFile(ack)
			states, decodeErr := finishAcknowledgedHosts(raw)
			if readErr != nil || decodeErr != nil || len(states) != 1 || states[key] != finishPending {
				return registration{}, errors.New("registration started without a pending claim")
			}
			return registration{Outcome: "applied"}, nil
		}, log: func(line string) { t.Log(line) }}
	type completed struct {
		result installFinish
		err    error
	}
	done := make(chan completed, 2)
	for _, program := range []string{source, hostConnector(base)} {
		attempt := steps
		attempt.executable = program
		checks := 0
		attempt.verify = func(file *os.File) identity.Code {
			checks++
			// The second held-image check follows the initial record read
			// and precedes the CAS claim in each automatic attempt.
			if checks == 2 {
				prepared <- struct{}{}
				<-release
			}
			return verifyHeld(file)
		}
		go func() {
			result, err := attempt.runFixture(ctx, base)
			done <- completed{result, err}
		}()
	}
	for range 2 {
		select {
		case <-prepared:
		case got := <-done:
			close(release)
			<-done
			t.Fatalf("Finish stopped before contending for the same host: %+v, %v", got.result, got.err)
		}
	}
	close(release)
	one, two := <-done, <-done
	if errors.Is(one.err, errFinishAcknowledged) {
		one, two = two, one
	}
	if !errors.Is(one.err, errNoRuntime) || one.result.Registration.Outcome != "applied" ||
		!errors.Is(two.err, errFinishAcknowledged) || two.result.Registration.Outcome != "" || calls.Load() != 1 {
		t.Fatalf("overlapping Finish: %+v, %+v, %d registration calls", one, two, calls.Load())
	}
	raw, readErr := os.ReadFile(ack)
	states, decodeErr := finishAcknowledgedHosts(raw)
	if readErr != nil || decodeErr != nil || len(states) != 1 || states[key] != finishApplied {
		t.Fatalf("successful registration did not finish its claim: %q, %v, %v", raw, readErr, decodeErr)
	}
}

func TestInstallFinishRecordsOnlyCompleteTransferredPacks(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	sourceNode := packageNodeFolder(folders.Local)
	source := filepath.Join(sourceNode, "comfyui-connector.exe")
	writeFixture(t, source, "connector")
	writeFixture(t, filepath.Join(sourceNode, "__init__.py"), "# node pack")
	target := portableCopy(t, filepath.Join(root, "target"), "connector")
	targetNode := filepath.Dir(hostConnector(target))
	writeFixture(t, filepath.Join(sourceNode, "00-first.txt"), "first transferred file")
	writeFixture(t, filepath.Join(sourceNode, "zz-last.txt"), "last transferred file")
	writeFixture(t, filepath.Join(targetNode, "zz-last.txt"), "stale file")
	writeFixture(t, filepath.Join(targetNode, "target-only.txt"), "the person's file")
	lock, err := holdImage(filepath.Join(targetNode, "zz-last.txt"), verifyHeld)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	previous := installedRecord{Node: sourceNode, Version: "0.8.1", Connector: digestOf("connector")}
	if err := writeInstalled(folders.Local, previous, nil); err != nil {
		t.Fatal(err)
	}
	steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: source,
		version: "0.9.0", verify: verifyHeld,
		register: func(_ context.Context, connector *heldImage) (registration, error) {
			if connector.path != hostConnector(target) || connector.digest != previous.Connector {
				t.Fatalf("wrong connector registered: %s %s", connector.path, connector.digest)
			}
			if writable, err := os.OpenFile(source, os.O_WRONLY, 0); err == nil {
				writable.Close()
				t.Fatal("the package source's image hold ended before registration")
			}
			return registration{Outcome: "applied"}, nil
		}, log: func(line string) { t.Log(line) }}
	result, err := steps.runFixture(t.Context(), target)
	if !errors.Is(err, errNodePackDiffers) || result.Registration.Outcome != "" || result.Shortcut != "" {
		t.Fatalf("differing pack result %+v error %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(targetNode, "00-first.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("transfer touched an earlier member: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(targetNode, "zz-last.txt")); err != nil || string(got) != "stale file" {
		t.Fatalf("transfer touched the differing member: %q %v", got, err)
	}
	i, _ := fixtureIntegration(t, target, folders)
	if record, ok := i.installedSource(); !ok || record.Node != previous.Node || record.Version != previous.Version || installedFiles(t, folders.Local) != nil {
		t.Fatalf("partial transfer replaced the receipt: %+v %v", record, ok)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(targetNode, "zz-last.txt")); err != nil {
		t.Fatal(err)
	}
	result, err = steps.runFixture(t.Context(), target)
	if !errors.Is(err, errNoRuntime) || result.Registration.Outcome != "applied" {
		t.Fatalf("complete transfer result %+v error %v", result, err)
	}
	record, ok := i.installedSource()
	files := installedFiles(t, folders.Local)
	if !ok || record.Node != targetNode || record.Version != "0.9.0" || len(files) != 4 ||
		files["00-first.txt"] != digestOf("first transferred file") || files["zz-last.txt"] != digestOf("last transferred file") ||
		files["target-only.txt"] != "" {
		t.Fatalf("complete transfer receipt: %+v %v, files %+v", record, ok, files)
	}
	if got, err := os.ReadFile(filepath.Join(targetNode, "target-only.txt")); err != nil || string(got) != "the person's file" {
		t.Fatalf("target-only file: %q %v", got, err)
	}
	members, err := nodePackTree(t.Context(), sourceNode)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(targetNode, "zz-last.txt"), "last overwritten file")
	held, err := holdImage(hostConnector(target), verifyHeld)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if _, err := installedNodeDigests(t.Context(), sourceNode, members, held, true); err == nil || !strings.Contains(err.Error(), "zz-last.txt changed") {
		t.Fatalf("a changed sibling was not distinguished from the transfer: %v", err)
	}
}

func TestInstallFinishKeepsReceiptWhenTheConnectorHasAnAlias(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	base := portableCopy(t, filepath.Join(root, "host"), "connector")
	connector := hostConnector(base)
	node := filepath.Dir(connector)
	if err := os.Link(connector, filepath.Join(node, "another-name.exe")); err != nil {
		t.Fatal(err)
	}
	previous := installedRecord{Node: node, Version: "0.8.1", Connector: digestOf("connector")}
	if err := writeInstalled(folders.Local, previous, nil); err != nil {
		t.Fatal(err)
	}
	steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: connector,
		version: "0.9.0", verify: verifyHeld,
		// Isolate receipt preservation. Native register-self independently
		// declines an executable with multiple links.
		register: func(context.Context, *heldImage) (registration, error) {
			return registration{Outcome: "applied"}, nil
		}, log: func(line string) { t.Log(line) }}
	result, err := steps.runFixture(t.Context(), "")
	if err == nil || errors.Is(err, errNoRuntime) || result.Registration.Outcome != "applied" {
		t.Fatalf("connector alias result %+v error %v", result, err)
	}
	i, _ := fixtureIntegration(t, base, folders)
	if record, ok := i.installedSource(); !ok || record.Version != previous.Version || installedFiles(t, folders.Local) != nil {
		t.Fatalf("connector alias replaced the receipt: %+v %v", record, ok)
	}
}

func TestInstallFinishMeasuresTheExactHeldConnector(t *testing.T) {
	base := portableCopy(t, t.TempDir(), "connector")
	name := filepath.Base(hostConnector(base))
	node := filepath.Dir(hostConnector(base))
	different := filepath.Join(node, "different.exe")
	writeFixture(t, different, "connector")
	held, err := holdImage(different, verifyHeld)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	// An equal leaf and equal bytes cannot substitute for the held file ID.
	held.path = hostConnector(base)
	if _, err := installedNodeDigests(t.Context(), node, []nodePackMember{{rel: name}}, held, true); err == nil {
		t.Fatal("a different file supplied the connector member")
	}
	if _, err := installedNodeDigests(t.Context(), node, []nodePackMember{{rel: "__init__.py"}}, held, true); err == nil {
		t.Fatal("a pack without the held connector was admitted")
	}
}

func TestInstallFinishReceiptStaysWithinTheOriginalBound(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	base := portableCopy(t, filepath.Join(root, "host"), "connector")
	record := installedRecord{Node: filepath.Dir(hostConnector(base)), Version: "0.9.0", Connector: digestOf("connector")}
	files := map[string]string{strings.Repeat("&", recordLimit/4): digestOf("file")}
	if err := writeInstalled(folders.Local, record, files); err != nil {
		t.Fatal(err)
	}
	if _, err := readBounded(installedFile(folders.Local), recordLimit); err != nil {
		t.Fatal("an earlier connector could not read the receipt:", err)
	}
	i, _ := fixtureIntegration(t, base, folders)
	got, ok := i.installedSource()
	if observed := installedFiles(t, folders.Local); !ok || got != record || observed != nil {
		t.Fatalf("receipt version %q, node %q, digest count %d, readable %v", got.Version, got.Node, len(observed), ok)
	}
}

func TestInstallFinishSourceIgnoresMalformedOptionalDigests(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	base := portableCopy(t, filepath.Join(root, "host"), "connector")
	node, digest := filepath.Dir(hostConnector(base)), digestOf("connector")
	raw, err := json.Marshal(map[string]any{
		"node": node, "version": "0.9.0", "connector_sha256": digest,
		"files": map[string]int{"__init__.py": 42},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, installedFile(folders.Local), string(raw))
	i, _ := fixtureIntegration(t, base, folders)
	if got, ok := i.installedSource(); !ok || got.Node != node || got.Version != "0.9.0" || got.Connector != digest {
		t.Fatalf("legacy source was not selected: %+v %v", got, ok)
	}
}

func TestInstallFinishLeavesAnOAPlacedHostUntouched(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	build := oaBuild(t, folders.Local, "0.7.2", map[string]string{"ComfyUI/main.py": "server"})
	base := filepath.Join(build, "ComfyUI")
	writeFixture(t, hostConnector(base), "connector")
	writeFixture(t, filepath.Join(base, "custom_nodes", nodeFolder, "__init__.py"), "")
	steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: hostConnector(base), version: "0.9.0",
		verify: verifyHeld,
		register: func(context.Context, *heldImage) (registration, error) {
			t.Fatal("OA-placed Finish tried to register")
			return registration{}, nil
		}, log: func(line string) { t.Log(line) }}
	result, err := steps.runFixture(t.Context(), base)
	if !errors.Is(err, errNotAComfyFolder) || result.Shortcut != "" {
		t.Fatalf("install-finish %+v", result)
	}
	if _, err := os.Stat(filepath.Join(base, "main.py")); err != nil {
		t.Fatal("the connected ComfyUI lost a file:", err)
	}
	if _, err := os.Stat(filepath.Join(build, oaBuildReceipt)); err != nil {
		t.Fatal("the connected build lost its receipt:", err)
	}
}

func TestInstallFinishKeepsPreviousBuildWhenConnectionIsUnsettled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer registration
		err    error
	}{
		{name: "pending move", answer: registration{Outcome: "applied", Reason: "move_pending"}},
		{name: "pending removal", answer: registration{Outcome: "conflict", Reason: "removing"}},
		{name: "runtime unavailable", err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := privateTempDir(t)
			folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
			base := portableCopy(t, filepath.Join(root, "new"), "connector")
			previous := oaBuild(t, folders.Local, "0.7.2", map[string]string{"ComfyUI/main.py": "server"})
			steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: hostConnector(base),
				verify:   verifyHeld,
				register: func(context.Context, *heldImage) (registration, error) { return tc.answer, tc.err },
				log:      func(line string) { t.Log(line) }}
			result, _ := steps.runFixture(t.Context(), "")
			if result.Registration != tc.answer {
				t.Fatalf("unexpected install finish: %+v", result)
			}
			for _, name := range []string{"ComfyUI/main.py", "OA-PROVENANCE.json", oaBuildReceipt} {
				if _, err := os.Stat(filepath.Join(previous, filepath.FromSlash(name))); err != nil {
					t.Fatalf("the previous build lost %s: %v", name, err)
				}
			}
		})
	}
}

func TestInstallFinishRefusesAConnectorWithDifferentHeldBytes(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	base := portableCopy(t, filepath.Join(root, "new"), "replacement")
	source := filepath.Join(packageNodeFolder(folders.Local), "comfyui-connector.exe")
	writeFixture(t, source, "own connector")
	steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: source,
		verify: verifyHeld,
		register: func(context.Context, *heldImage) (registration, error) {
			t.Fatal("a replacement with different bytes reached registration")
			return registration{}, nil
		}, log: func(line string) { t.Log(line) }}
	if result, err := steps.runFixture(t.Context(), base); !errors.Is(err, errNodePackDiffers) || result.Registration.Outcome != "" {
		t.Fatalf("replacement result %+v error %v", result, err)
	}
}

func TestInstallFinishRefusesUnknownSourceWithoutEffects(t *testing.T) {
	for _, mode := range []string{"explicit host", "only host", "different own host", "package junction", "package short spelling"} {
		t.Run(mode, func(t *testing.T) {
			root := privateTempDir(t)
			folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
			base := portableCopy(t, filepath.Join(root, "host"), "connector")
			source := filepath.Join(root, "outside", "comfyui-connector.exe")
			writeFixture(t, source, "connector")
			chosen := base
			switch mode {
			case "only host":
				chosen = ""
			case "different own host":
				source = hostConnector(portableCopy(t, filepath.Join(root, "other-host"), "connector"))
			case "package junction":
				junction(t, packageNodeFolder(folders.Local), filepath.Dir(source))
				source = filepath.Join(packageNodeFolder(folders.Local), filepath.Base(source))
			case "package short spelling":
				fixed := filepath.Join(packageNodeFolder(folders.Local), filepath.Base(source))
				writeFixture(t, fixed, "connector")
				short, err := placetest.ShortName(fixed)
				if err != nil {
					t.Skipf("the disposable volume has no short spelling: %v", err)
				}
				source = short
			}
			steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders, Added: []string{base}},
				executable: source, version: "0.9.0", verify: verifyHeld,
				register: func(context.Context, *heldImage) (registration, error) {
					t.Fatal("an unknown source reached registration")
					return registration{}, nil
				}, panel: filepath.Join(root, "fixture-panel.exe"), log: func(line string) { t.Log(line) }}
			before := observePack(t, base)
			result, err := steps.runFixture(t.Context(), chosen)
			if !errors.Is(err, errFinishSourceUnknown) || !slices.Equal(result.Problems, []string{errFinishSourceUnknown.Error()}) ||
				result.Registration.Outcome != "" || result.Shortcut != "" {
				t.Fatalf("unknown source result %+v, err %v", result, err)
			}
			if after := observePack(t, base); !maps.Equal(before, after) {
				t.Fatalf("unknown Finish changed the host: %v -> %v", before, after)
			}
			for _, absent := range []string{installedFile(folders.Local), startMenuPrograms(folders.Roaming)} {
				if _, err := os.Stat(absent); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("unknown Finish touched %s: %v", absent, err)
				}
			}
		})
	}
}

func (steps finishSteps) runFixture(ctx context.Context, chosen string) (installFinish, error) {
	return steps.run(ctx, chosen, func() (string, error) { return steps.executable, nil })
}

func TestInstallFinishRefusesAMovedRunningConnector(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reads int
	}{
		{name: "loader path holds a different file", reads: 0},
		{name: "current image changes while opening the hold", reads: 1},
		{name: "current image changes before placement", reads: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := privateTempDir(t)
			folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
			source := filepath.Join(packageNodeFolder(folders.Local), "comfyui-connector.exe")
			moved := filepath.Join(root, "moved-connector.exe")
			writeFixture(t, source, "matching fixture bytes")
			writeFixture(t, moved, "matching fixture bytes")
			writeFixture(t, filepath.Join(filepath.Dir(source), "__init__.py"), "# node pack")
			base := filepath.Join(root, "host")
			writeFixture(t, filepath.Join(base, "custom_nodes", "notes.txt"), "person's file")
			steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: source,
				version: "0.9.0", verify: verifyHeld, panel: filepath.Join(root, "panel.exe"), log: func(line string) { t.Log(line) },
				register: func(context.Context, *heldImage) (registration, error) {
					t.Fatal("an unproved running image reached registration")
					return registration{}, nil
				}}
			reads := 0
			result, err := steps.run(t.Context(), base, func() (string, error) {
				reads++
				if reads > tc.reads {
					return moved, nil
				}
				return source, nil
			})
			if !errors.Is(err, errFinishSourceUnknown) || result.Registration.Outcome != "" || result.Shortcut != "" {
				t.Fatalf("unproved running image result %+v, error %v", result, err)
			}
			for _, absent := range []string{filepath.Dir(hostConnector(base)), installedFile(folders.Local), startMenuPrograms(folders.Roaming)} {
				if _, err := os.Stat(absent); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("unproved running image touched %s: %v", absent, err)
				}
			}
		})
	}
}

func TestInstallFinishRefusesAHostMovedBeforeFinish(t *testing.T) {
	root := privateTempDir(t)
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	source := filepath.Join(packageNodeFolder(folders.Local), "comfyui-connector.exe")
	writeFixture(t, source, "connector")
	base := portableCopy(t, filepath.Join(root, "host"), "connector")
	moved := filepath.Join(root, "moved")
	if err := os.Rename(base, moved); err != nil {
		t.Fatal(err)
	}
	steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders, Added: []string{moved}},
		executable: source, version: "0.9.0", verify: verifyHeld,
		register: func(context.Context, *heldImage) (registration, error) {
			t.Fatal("Finish with a moved explicit host reached registration")
			return registration{}, nil
		}, panel: filepath.Join(root, "fixture-panel.exe"), log: func(line string) { t.Log(line) }}
	before := observePack(t, moved)
	result, err := steps.runFixture(t.Context(), base)
	if !errors.Is(err, errNotAComfyFolder) || result.Registration.Outcome != "" || result.Shortcut != "" {
		t.Fatalf("moved host result %+v, err %v", result, err)
	}
	if after := observePack(t, moved); !maps.Equal(before, after) {
		t.Fatalf("Finish changed the moved host: %v -> %v", before, after)
	}
}

func TestInstallFinishKeepsPackageAdditionsWhenItStopsBeforeRecording(t *testing.T) {
	for _, tc := range []struct {
		name        string
		out         string
		err         error
		want        string
		cancelAfter bool
	}{
		{name: "declined", out: `{"outcome":"conflict","reason":"removing"}`, err: errors.New("child refused"), want: "conflict"},
		{name: "unconfirmed exit", out: `{"outcome":"applied"}`, err: context.Canceled},
		{name: "applied but completion save canceled", out: `{"outcome":"applied"}`, cancelAfter: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := privateTempDir(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
			source := filepath.Join(packageNodeFolder(folders.Local), "comfyui-connector.exe")
			writeFixture(t, source, "connector")
			writeFixture(t, filepath.Join(filepath.Dir(source), "__init__.py"), "# node pack")
			base := filepath.Join(root, "empty")
			writeFixture(t, filepath.Join(base, "custom_nodes", "notes.txt"), "person's file")
			calls := 0
			steps := finishSteps{folders: folders, finder: hostFinder{Folders: folders}, executable: source,
				version: "0.9.0", verify: verifyHeld, panel: filepath.Join(root, "fixture-panel.exe"), log: func(line string) { t.Log(line) },
				register: func(_ context.Context, image *heldImage) (registration, error) {
					calls++
					if image.path != hostConnector(base) || image.digest != digestOf("connector") {
						t.Fatalf("wrong connector touched: %s", image.path)
					}
					answer, err := registrationResult(tc.out, tc.err)
					if tc.cancelAfter {
						cancel()
					}
					return answer, err
				}}
			result, err := steps.runFixture(ctx, base)
			if err == nil || result.Registration.Outcome != tc.want || result.Shortcut != "" {
				t.Fatalf("failed registration result %+v, err %v", result, err)
			}
			if tc.want == "" && tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("unconfirmed exit cause lost: %v", err)
			}
			if tc.cancelAfter && !errors.Is(err, context.Canceled) {
				t.Fatalf("the caller's cancellation was lost: %v", err)
			}
			key, err := packDirectoryKey(t.Context(), base)
			if err != nil {
				t.Fatal(err)
			}
			ack := filepath.Join(integrationFolder(folders.Local), finishAcknowledgementFile)
			before, err := os.ReadFile(ack)
			if err != nil {
				t.Fatal(err)
			}
			states, err := finishAcknowledgedHosts(before)
			if err != nil || len(states) != 1 || states[key] != finishPending {
				t.Fatalf("unsettled registration lost its claim: %q, %v", before, err)
			}
			result, err = steps.runFixture(t.Context(), base)
			if !errors.Is(err, errFinishAcknowledged) || result.Registration.Outcome != "" || calls != 1 {
				t.Fatalf("automatic retry after failed completion: %+v, %v, %d calls", result, err, calls)
			}
			if after, err := os.ReadFile(ack); err != nil || string(after) != string(before) {
				t.Fatalf("automatic retry changed the unsettled claim: %q, %v", after, err)
			}
			for _, absent := range []string{installedFile(folders.Local), startMenuPrograms(folders.Roaming)} {
				if _, err := os.Stat(absent); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("failed registration touched %s: %v", absent, err)
				}
			}
			if content, err := os.ReadFile(hostConnector(base)); err != nil || string(content) != "connector" {
				t.Fatalf("the added connector did not stay: %q, err %v", content, err)
			}
			if content, err := os.ReadFile(filepath.Join(base, "custom_nodes", "notes.txt")); err != nil || string(content) != "person's file" {
				t.Fatalf("the person's file changed: %q, err %v", content, err)
			}
		})
	}
}

// A version of the previous build behind a junction is not listed, and its
// files stay.
func TestAPreviousBuildBehindAJunctionIsNotListed(t *testing.T) {
	root := privateTempDir(t)
	local := filepath.Join(root, "Local")
	elsewhere := filepath.Join(root, "elsewhere")
	version := oaBuild(t, elsewhere, "0.7.2", map[string]string{"ComfyUI/main.py": "server"})
	junction(t, filepath.Join(local, "OA"), filepath.Join(elsewhere, "OA"))
	if roots := oaBuildRoots(local); len(roots) != 0 {
		t.Fatalf("a version behind a junction is listed: %v", roots)
	}
	if _, err := os.Stat(filepath.Join(version, "ComfyUI", "main.py")); err != nil {
		t.Fatal("a file behind the junction is gone:", err)
	}
}
