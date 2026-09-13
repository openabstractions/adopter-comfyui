//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// The tests of ruling 2026-12-06 comfy-plugin-upgrade, section 9. Each runs
// the real install-finish from the fixed package folder into a throwaway
// host, with placed.json written by a real earlier Finish.

var (
	packV1 = map[string]string{
		connectorName: "connector v1",
		"__init__.py": "init v1",
		"oa_lease.py": "lease v1",
		"web/oa.js":   "js v1",
		"old_only.py": "dropped v1",
	}
	packV2 = map[string]string{
		connectorName: "connector v2",
		"__init__.py": "init v2",
		"oa_lease.py": "lease v2",
		"web/oa.js":   "js v2",
		"new_only.py": "new v2",
	}
)

type upgradeHost struct {
	t          *testing.T
	root       string
	folders    accountFolders
	pkg        string
	base       string
	node       string
	registered int
}

func newUpgradeHost(t *testing.T, files map[string]string) *upgradeHost {
	t.Helper()
	root := privateTempDir(t)
	h := &upgradeHost{t: t, root: root,
		folders: accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}}
	if err := os.MkdirAll(h.folders.Local, 0o700); err != nil {
		t.Fatal(err)
	}
	h.pkg = packageNodeFolder(h.folders.Local)
	// A short host folder keeps stage and aside names below MAX_PATH.
	h.base = filepath.Join(root, "c")
	h.node = filepath.Join(h.base, "custom_nodes", nodeFolder)
	writeFixture(t, filepath.Join(h.base, "main.py"), "")
	if err := os.MkdirAll(filepath.Join(h.base, "custom_nodes"), 0o700); err != nil {
		t.Fatal(err)
	}
	readStartShortcut = func(string) (startShortcut, error) { return startShortcut{}, fs.ErrNotExist }
	writeStartShortcut = func(string, startShortcut) error { return nil }
	t.Cleanup(func() { readStartShortcut, writeStartShortcut = readShellLink, writeShellLink })
	h.setPackage(files)
	return h
}

// setPackage makes the fixed package folder hold files, as a newer MSI does.
func (h *upgradeHost) setPackage(files map[string]string) {
	h.t.Helper()
	if err := os.RemoveAll(h.pkg); err != nil {
		h.t.Fatal(err)
	}
	for rel, body := range files {
		writeFixture(h.t, filepath.Join(h.pkg, filepath.FromSlash(rel)), body)
	}
}

// finish runs install-finish --connect from the package folder for the host.
func (h *upgradeHost) finish() (installFinish, error) {
	h.t.Helper()
	return h.finishAs(true)
}

// finishAs runs install-finish --host for the host, the MSI's automatic run,
// or with connect the person's explicit Connect.
func (h *upgradeHost) finishAs(connect bool) (installFinish, error) {
	h.t.Helper()
	steps := finishSteps{folders: h.folders, finder: hostFinder{Folders: h.folders},
		executable: filepath.Join(h.pkg, connectorName), version: "0.9.0", connect: connect, verify: verifyHeld,
		register: func(_ context.Context, connector *heldImage) (registration, error) {
			if connector.path != hostConnector(h.base) {
				h.t.Fatalf("registered %s", connector.path)
			}
			h.registered++
			return registration{Outcome: "applied"}, nil
		},
		panel: filepath.Join(h.root, panelProgramName), log: func(line string) { h.t.Log(line) }}
	return steps.runFixture(h.t.Context(), h.base)
}

func (h *upgradeHost) mustFinish() installFinish {
	h.t.Helper()
	result, err := h.finish()
	if err != nil || result.Registration.Outcome != "applied" {
		h.t.Fatalf("Finish %+v, %v", result, err)
	}
	return result
}

func (h *upgradeHost) proof() packProof {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(hostRecordFolder(h.folders.Local, h.base), placedRecord))
	if err != nil {
		h.t.Fatal(err)
	}
	var proof packProof
	if err := json.Unmarshal(raw, &proof); err != nil {
		h.t.Fatal(err)
	}
	return proof
}

// generations lists the generation folders in the pack.
func (h *upgradeHost) generations() []string {
	h.t.Helper()
	entries, err := os.ReadDir(filepath.Join(h.node, replacedFolder))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	var dirs []string
	for _, entry := range entries {
		dirs = append(dirs, filepath.Join(h.node, replacedFolder, entry.Name()))
	}
	return dirs
}

// packBodies is every file below dir by forward-slash name, stages included.
func packBodies(t *testing.T, dir string) map[string]string {
	t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		got[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// wantPack checks each named file in the host's pack.
func (h *upgradeHost) wantPack(want map[string]string) {
	h.t.Helper()
	got := packBodies(h.t, h.node)
	for rel, body := range want {
		if got[rel] != body {
			h.t.Errorf("%s holds %q, want %q", rel, got[rel], body)
		}
	}
}

// Test 1: an upgrade with nothing edited.
func TestPackUpgradeReplacesEveryUneditedFile(t *testing.T) {
	h := newUpgradeHost(t, packV1)
	if result := h.mustFinish(); result.Restart || len(result.Kept) != 0 {
		t.Fatalf("first Finish %+v", result)
	}
	first := h.proof()
	if len(first.Files) != len(packV1) || first.Files["web/oa.js"] != digestOf("js v1") || !strings.EqualFold(first.Node, h.node) {
		t.Fatalf("first placed.json %+v", first)
	}
	h.setPackage(packV2)
	result := h.mustFinish()
	if !result.Restart || len(result.Kept) != 0 || h.registered != 2 {
		t.Fatalf("upgrade %+v, %d registrations", result, h.registered)
	}
	h.wantPack(packV2)
	if _, err := os.Stat(filepath.Join(h.node, "old_only.py")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the dropped file kept its name: %v", err)
	}
	gens := h.generations()
	if len(gens) != 1 {
		t.Fatalf("generation folders %v", gens)
	}
	if aside := packBodies(t, gens[0]); !maps.Equal(aside, packV1) {
		t.Fatalf("the generation folder holds %v, want %v", aside, packV1)
	}
	record, err := os.ReadFile(filepath.Join(hostRecordFolder(h.folders.Local, h.base), "replaced", filepath.Base(gens[0])+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var generation packGenerationRecord
	if err := json.Unmarshal(record, &generation); err != nil || len(generation.Files) != len(packV1) {
		t.Fatalf("generation record %s, %v", record, err)
	}
	for _, file := range generation.Files {
		if file.SHA256 != digestOf(packV1[file.Rel]) || file.Key == "" {
			t.Fatalf("generation record entry %+v", file)
		}
	}
	second := h.proof()
	if len(second.Files) != len(packV2) {
		t.Fatalf("upgrade placed.json %+v", second)
	}
	for rel, body := range packV2 {
		if second.Files[rel] != digestOf(body) {
			t.Fatalf("upgrade placed.json %s = %s", rel, second.Files[rel])
		}
	}
}

// Test 2: edited files and a person's file at a new pack name stay.
func TestPackUpgradeKeepsThePersonsFiles(t *testing.T) {
	h := newUpgradeHost(t, packV1)
	h.mustFinish()
	writeFixture(t, filepath.Join(h.node, "oa_lease.py"), "person's lease")
	writeFixture(t, filepath.Join(h.node, "web", "oa.js"), "person's js")
	writeFixture(t, filepath.Join(h.node, "new_only.py"), "person's new file")
	h.setPackage(packV2)
	result := h.mustFinish()
	if !slices.Equal(result.Kept, []string{"new_only.py", "oa_lease.py", "web/oa.js"}) || !result.Restart {
		t.Fatalf("upgrade %+v", result)
	}
	h.wantPack(map[string]string{"oa_lease.py": "person's lease", "web/oa.js": "person's js", "new_only.py": "person's new file",
		"__init__.py": "init v2", connectorName: "connector v2"})
	proof := h.proof()
	for _, kept := range result.Kept {
		if proof.Files[kept] != "" {
			t.Fatalf("placed.json lists the kept %s", kept)
		}
	}
	// The next upgrade keeps them again.
	h.setPackage(packV1)
	if result := h.mustFinish(); !slices.Equal(result.Kept, []string{"oa_lease.py", "web/oa.js"}) {
		t.Fatalf("second upgrade %+v", result)
	}
}

// Test 3: an edited connector refuses, and nothing in the host changes.
func TestPackUpgradeRefusesAnEditedConnector(t *testing.T) {
	h := newUpgradeHost(t, packV1)
	h.mustFinish()
	writeFixture(t, hostConnector(h.base), "person's connector")
	h.setPackage(packV2)
	before := observePack(t, h.base)
	result, err := h.finish()
	if !errors.Is(err, errNodePackDiffers) || result.Registration.Outcome != "" || h.registered != 1 {
		t.Fatalf("edited connector %+v, %v", result, err)
	}
	if after := observePack(t, h.base); !maps.Equal(before, after) {
		t.Fatalf("the refusal changed the host: %v -> %v", before, after)
	}
}

// Test 4: no proof, a proof for another host and a proof for a replaced
// folder refuse as question 115 does.
func TestPackUpgradeWithoutProofRefuses(t *testing.T) {
	for _, mode := range []string{"no record", "another host", "folder moved"} {
		t.Run(mode, func(t *testing.T) {
			h := newUpgradeHost(t, packV1)
			h.mustFinish()
			record := filepath.Join(hostRecordFolder(h.folders.Local, h.base), placedRecord)
			switch mode {
			case "no record":
				if err := os.Remove(record); err != nil {
					t.Fatal(err)
				}
			case "another host":
				proof := h.proof()
				proof.Node = filepath.Join(h.root, "other", "ComfyUI", "custom_nodes", nodeFolder)
				raw, err := json.Marshal(proof)
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, record, string(raw))
			case "folder moved":
				moved := h.node + "-moved"
				if err := os.Rename(h.node, moved); err != nil {
					t.Fatal(err)
				}
				for rel, body := range packBodies(t, moved) {
					writeFixture(t, filepath.Join(h.node, filepath.FromSlash(rel)), body)
				}
			}
			h.setPackage(packV2)
			before := observePack(t, h.base)
			result, err := h.finish()
			if !errors.Is(err, errNodePackDiffers) || result.Registration.Outcome != "" ||
				!strings.Contains(strings.Join(result.Problems, " "), "Nothing was changed") {
				t.Fatalf("unproven upgrade %+v, %v", result, err)
			}
			if after := observePack(t, h.base); !maps.Equal(before, after) {
				t.Fatalf("the refusal changed the host: %v -> %v", before, after)
			}
		})
	}
}

// Test 5: a dropped file moves aside; an edited dropped file stays.
func TestPackUpgradeRetiresDroppedFiles(t *testing.T) {
	v1 := maps.Clone(packV1)
	v1["old_edited.py"] = "dropped and edited v1"
	h := newUpgradeHost(t, v1)
	h.mustFinish()
	writeFixture(t, filepath.Join(h.node, "old_edited.py"), "person's edit")
	h.setPackage(packV2)
	result := h.mustFinish()
	if !slices.Equal(result.Kept, []string{"old_edited.py"}) {
		t.Fatalf("upgrade %+v", result)
	}
	h.wantPack(map[string]string{"old_edited.py": "person's edit"})
	if _, err := os.Stat(filepath.Join(h.node, "old_only.py")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the dropped file kept its name: %v", err)
	}
	gens := h.generations()
	if len(gens) != 1 || packBodies(t, gens[0])["old_only.py"] != "dropped v1" {
		t.Fatalf("the dropped file is not in the generation folder: %v", gens)
	}
}

// Test 6: the host's connector runs from the pack during the update. It
// keeps running from the generation folder, and the new connector takes the
// registered name. This decides the ruling's untested assumption.
func TestPackUpgradeMovesARunningConnector(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	v1, v2 := maps.Clone(packV1), maps.Clone(packV2)
	v1[connectorName] = string(image)
	v2[connectorName] = string(image) + "v2"
	h := newUpgradeHost(t, v1)
	h.mustFinish()
	running := exec.Command(hostConnector(h.base))
	running.Env = append(os.Environ(), "OA_STANDIN_SLEEP=1")
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = running.Process.Kill()
		_ = running.Wait()
	})
	h.setPackage(v2)
	result := h.mustFinish()
	if !result.Restart {
		t.Fatalf("upgrade %+v", result)
	}
	if got, err := os.ReadFile(hostConnector(h.base)); err != nil || string(got) != v2[connectorName] {
		t.Fatalf("the registered name does not hold the new connector: %v", err)
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(running.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(process)
	if event, err := windows.WaitForSingleObject(process, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("the running connector ended: %d, %v", event, err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(process, 0, &buf[0], &n); err != nil {
		t.Fatal(err)
	}
	gens := h.generations()
	want := filepath.Join(gens[0], connectorName)
	if got := windows.UTF16ToString(buf[:n]); len(gens) != 1 || !strings.EqualFold(got, want) {
		t.Fatalf("the running connector's image is %s, want %s", got, want)
	}
}

// Test 7: a file held without delete sharing stops the update there; a
// second Finish after release completes the pack.
func TestPackUpgradeStopsAtAFileInUseAndResumes(t *testing.T) {
	h := newUpgradeHost(t, packV1)
	h.mustFinish()
	h.setPackage(packV2)
	held, err := openHeldFile(filepath.Join(h.node, "web", "oa.js"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	result, err := h.finish()
	var inUse *packInUseError
	if !errors.As(err, &inUse) || result.Registration.Outcome != "" || h.registered != 1 ||
		!strings.Contains(strings.Join(result.Problems, " "), "Some files were updated. Close ComfyUI and connect it again.") {
		t.Fatalf("in-use Finish %+v, %v", result, err)
	}
	h.wantPack(map[string]string{"oa_lease.py": "lease v2", "new_only.py": "new v2",
		"web/oa.js": "js v1", "__init__.py": "init v1", connectorName: "connector v1", "old_only.py": "dropped v1"})
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if result := h.mustFinish(); h.registered != 2 || !result.Restart {
		t.Fatalf("resumed Finish %+v", result)
	}
	h.wantPack(packV2)
	if len(h.proof().Files) != len(packV2) {
		t.Fatalf("resumed placed.json %+v", h.proof())
	}
}

// everyBodyKept checks that every old byte is at its name or in a
// generation folder.
func (h *upgradeHost) everyBodyKept(old map[string]string) {
	h.t.Helper()
	found := map[string]bool{}
	for _, body := range packBodies(h.t, h.node) {
		found[body] = true
	}
	for rel, body := range old {
		if !found[body] {
			h.t.Fatalf("the old %s is lost", rel)
		}
	}
}

// Test 8: a stop after each step loses no file, and the next Finish
// completes the pack.
func TestPackUpgradeSurvivesAStopAfterEachStep(t *testing.T) {
	for _, step := range []string{"generation", "staged", "opened", "moved aside", "published", "resolved", "retired"} {
		t.Run(step, func(t *testing.T) {
			h := newUpgradeHost(t, packV1)
			h.mustFinish()
			h.setPackage(packV2)
			stopped := false
			packStepDone = func(at string) error {
				if at == step && !stopped {
					stopped = true
					return errors.New("stopped at " + at)
				}
				return nil
			}
			t.Cleanup(func() { packStepDone = func(string) error { return nil } })
			if _, err := h.finish(); err == nil || !stopped {
				t.Fatalf("Finish did not stop at %s: %v", step, err)
			}
			h.everyBodyKept(packV1)
			h.mustFinish()
			h.wantPack(packV2)
			h.everyBodyKept(packV1)
			for rel := range packV1 {
				if packV2[rel] == "" {
					if _, err := os.Stat(filepath.Join(h.node, filepath.FromSlash(rel))); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("the dropped %s kept its name: %v", rel, err)
					}
				}
			}
		})
	}
}

// Test 9: links at the target, at .oa-replaced or at a generation folder,
// and a file swapped between plan and move, change no file outside the
// pack.
func TestPackUpgradeRefusesLinksAndSwaps(t *testing.T) {
	for _, mode := range []string{"target link", "replaced link", "generation link", "swapped file"} {
		t.Run(mode, func(t *testing.T) {
			h := newUpgradeHost(t, packV1)
			h.mustFinish()
			h.setPackage(packV2)
			outside := filepath.Join(h.root, "outside")
			if err := os.MkdirAll(outside, 0o700); err != nil {
				t.Fatal(err)
			}
			wantOK := false
			switch mode {
			case "target link":
				web := filepath.Join(h.node, "web")
				writeFixture(t, filepath.Join(outside, "oa.js"), "js v1")
				if err := os.Rename(web, h.node+"-web"); err != nil {
					t.Fatal(err)
				}
				junction(t, web, outside)
			case "replaced link":
				junction(t, filepath.Join(h.node, replacedFolder), outside)
			case "generation link":
				// The held generation folder can't be swapped for a link.
				wantOK = true
				packStepDone = func(at string) error {
					if at != "generation" {
						return nil
					}
					gens := h.generations()
					if err := os.Rename(gens[0], gens[0]+"-x"); err == nil {
						junction(t, gens[0], outside)
					}
					return nil
				}
			case "swapped file":
				packStepDone = func(at string) error {
					if at == "staged" {
						lease := filepath.Join(h.node, "oa_lease.py")
						if err := os.Rename(lease, lease+".before"); err != nil {
							t.Fatal(err)
						}
						writeFixture(t, lease, "lease v1")
					}
					return nil
				}
			}
			t.Cleanup(func() { packStepDone = func(string) error { return nil } })
			before := observePack(t, outside)
			result, err := h.finish()
			if (err == nil) != wantOK {
				t.Fatalf("%s Finish %+v, %v", mode, result, err)
			}
			if after := observePack(t, outside); !maps.Equal(before, after) {
				t.Fatalf("Finish changed a file outside the pack: %v -> %v", before, after)
			}
			if mode == "swapped file" {
				h.wantPack(map[string]string{"oa_lease.py": "lease v1", "oa_lease.py.before": "lease v1"})
			}
		})
	}
}

// Test 11: nodePackTree skips .oa-replaced at the pack root and stages at
// any depth.
func TestNodePackTreeSkipsReplacedFilesAndStages(t *testing.T) {
	source := filepath.Join(t.TempDir(), nodeFolder)
	for _, rel := range []string{"__init__.py", "web/oa.js", ".oa-replaced/0123/oa.js", "web/oa.js.0123.staged",
		"__init__.py.0123.staged", "deep/er/x.py.staged"} {
		writeFixture(t, filepath.Join(source, filepath.FromSlash(rel)), "body")
	}
	members, err := nodePackTree(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, member := range members {
		names = append(names, filepath.ToSlash(member.rel))
	}
	if want := []string{"__init__.py", "deep", "deep/er", "web", "web/oa.js"}; !slices.Equal(names, want) {
		t.Fatalf("members %v, want %v", names, want)
	}
}

// The MSI's automatic install-finish --host upgrades a host this install
// registered and keeps the person's changed file; Setup names it. A host
// whose connector is not the recorded registration still refuses.
func TestPackUpgradeByTheAutomaticHostFinish(t *testing.T) {
	h := newUpgradeHost(t, packV1)
	if result, err := h.finishAs(false); err != nil || result.Registration.Outcome != "applied" {
		t.Fatalf("first automatic Finish %+v, %v", result, err)
	}
	writeFixture(t, filepath.Join(h.node, "oa_lease.py"), "person's lease")
	h.setPackage(packV2)
	result, err := h.finishAs(false)
	if err != nil || result.Registration.Outcome != "applied" || h.registered != 2 || !result.Restart ||
		!slices.Equal(result.Kept, []string{"oa_lease.py"}) {
		t.Fatalf("automatic upgrade %+v, %v, %d registrations", result, err, h.registered)
	}
	h.wantPack(map[string]string{"oa_lease.py": "person's lease", "web/oa.js": "js v2", "__init__.py": "init v2", connectorName: "connector v2"})
	if line := keptLine(h.folders.Local, h.base); line != "Your changed files were kept: oa_lease.py" {
		t.Fatalf("Setup line %q", line)
	}
	installed, err := os.ReadFile(installedFile(h.folders.Local))
	if err != nil || !strings.Contains(string(installed), digestOf("connector v2")) {
		t.Fatalf("installed.json after the upgrade %s, %v", installed, err)
	}
	// Another registration: the connector differs from the recorded one.
	writeFixture(t, hostConnector(h.base), "connector v2")
	record := installedRecord{Node: h.node, Version: "0.9.0", Connector: digestOf("another registration")}
	if err := writeInstalled(h.folders.Local, record, nil); err != nil {
		t.Fatal(err)
	}
	h.setPackage(packV1)
	before := observePack(t, h.base)
	if result, err := h.finishAs(false); !errors.Is(err, errFinishAcknowledged) || h.registered != 2 {
		t.Fatalf("automatic Finish for another registration %+v, %v", result, err)
	}
	if after := observePack(t, h.base); !maps.Equal(before, after) {
		t.Fatalf("the refusal changed the host: %v -> %v", before, after)
	}
}

// An upgrade that stops after its first replacement records that file, so a
// newer Finish replaces everything instead of keeping it as changed
// (security review 2026-12-06, follow-up 1).
func TestPackUpgradeAfterAPartialUpgradeReplacesEverything(t *testing.T) {
	h := newUpgradeHost(t, packV1)
	h.mustFinish()
	h.setPackage(packV2)
	stopped := false
	packStepDone = func(at string) error {
		if at == "resolved" && !stopped {
			stopped = true
			return errors.New("stopped after the first replacement")
		}
		return nil
	}
	t.Cleanup(func() { packStepDone = func(string) error { return nil } })
	if _, err := h.finish(); err == nil || !stopped {
		t.Fatalf("Finish did not stop: %v", err)
	}
	h.wantPack(map[string]string{"oa_lease.py": "lease v2", "web/oa.js": "js v1"})
	packV3 := map[string]string{}
	for rel, body := range packV2 {
		packV3[rel] = strings.ReplaceAll(body, "v2", "v3")
	}
	h.setPackage(packV3)
	result := h.mustFinish()
	if len(result.Kept) != 0 || !result.Restart {
		t.Fatalf("Finish after the partial upgrade %+v", result)
	}
	h.wantPack(packV3)
	h.everyBodyKept(packV1)
}
