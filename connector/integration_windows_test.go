//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"golang.org/x/sys/windows"
)

// portableCopy lays out a portable ComfyUI under root with the integration
// in it, its connector holding connector, and answers its ComfyUI folder.
func portableCopy(t *testing.T, root, connector string) string {
	t.Helper()
	portable := filepath.Join(root, "ComfyUI_windows_portable")
	base := filepath.Join(portable, "ComfyUI")
	writeFixture(t, filepath.Join(base, "main.py"), "")
	writeFixture(t, filepath.Join(portable, "python_embeded", "python.exe"), "")
	writeFixture(t, hostConnector(base), connector)
	writeFixture(t, filepath.Join(base, "custom_nodes", nodeFolder, "__init__.py"), "# node pack")
	return base
}

func digestOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// junction makes link a junction to target.
func junction(t *testing.T, link, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v %s", err, out)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
}

// fixtureIntegration is the maintenance of the helper in base, with the
// copies under the added portable folders, recording each connector it
// asked to register.
func fixtureIntegration(t *testing.T, base string, folders accountFolders, added ...string) (*integration, *[]string) {
	t.Helper()
	install, err := findInstall(hostConnector(base), folders)
	if err != nil {
		t.Fatal(err)
	}
	i, err := newIntegration(install, folders, hostConnector(base), nil)
	if err != nil {
		t.Fatal(err)
	}
	i.finder = func() hostFinder { return hostFinder{Folders: folders, Added: added} }
	var mu sync.Mutex
	registered := &[]string{}
	i.start = func(_ context.Context, held *heldImage) (registration, error) {
		mu.Lock()
		defer mu.Unlock()
		*registered = append(*registered, held.path)
		return registration{Outcome: "applied"}, nil
	}
	return i, registered
}

// ask sends one request and, for a change, reads its result until it is
// done, as the adapter does.
func ask(t *testing.T, i *integration, request maintenanceRequest) maintenanceAnswer {
	t.Helper()
	send := func(request maintenanceRequest) maintenanceAnswer {
		raw, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		var answer maintenanceAnswer
		if err := json.Unmarshal(i.handle(raw), &answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	answer := send(request)
	for deadline := time.Now().Add(testWait(t)); answer.Outcome == "accepted" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		answer = send(maintenanceRequest{Op: "result", Ticket: answer.Ticket})
	}
	return answer
}

// Discovery finds a portable copy, ComfyUI Desktop's folder and Comfy
// Desktop's installs once each; an install Comfy Desktop has not finished
// hides its folder. The fixed OA placement roots are excluded regardless
// of receipts; ordinary hosts remain eligible.
func TestTheHelperFindsEachComfyCopyOnce(t *testing.T) {
	root := t.TempDir()
	local, roaming := filepath.Join(root, "Local"), filepath.Join(root, "Roaming")
	profile := filepath.Join(root, "profile")
	portable := portableCopy(t, filepath.Join(profile, "Desktop"), "connector")
	desktop := filepath.Join(root, "Documents", "ComfyUI")
	writeFixture(t, filepath.Join(desktop, "custom_nodes", "keep.txt"), "")
	writeFixture(t, filepath.Join(roaming, "ComfyUI", "config.json"), `{"basePath":"`+jsonPath(desktop)+`"}`)
	installed := filepath.Join(local, "Comfy-Desktop", "ComfyUI-Installs", "main")
	writeFixture(t, filepath.Join(installed, "ComfyUI", "custom_nodes", "keep.txt"), "")
	pending := filepath.Join(local, "Comfy-Desktop", "ComfyUI-Installs", "next")
	writeFixture(t, filepath.Join(pending, "ComfyUI", "custom_nodes", "keep.txt"), "")
	writeFixture(t, filepath.Join(roaming, "Comfy Desktop", "installations.json"),
		`[{"installPath":"`+jsonPath(installed)+`","status":"installed","sourceId":"local"},`+
			`{"installPath":"`+jsonPath(pending)+`","status":"installing","sourceId":"local"},`+
			`{"sourceId":"cloud","status":"installed"}]`)
	// A version of the previous build remains outside discovery.
	build := oaBuild(t, local, "0.7.2", map[string]string{"ComfyUI/main.py": "server"})
	writeFixture(t, filepath.Join(build, "ComfyUI", "custom_nodes", "keep.txt"), "")
	// The same mark files planted beside another copy: not marked.
	planted := filepath.Join(root, "planted")
	forged := portableCopy(t, planted, "connector")
	writeFixture(t, filepath.Join(planted, "ComfyUI_windows_portable", "OA-PROVENANCE.json"), "{}")
	writeFixture(t, filepath.Join(planted, "ComfyUI_windows_portable", oaBuildReceipt), "{}")

	found := hostFinder{Folders: accountFolders{Local: local, Roaming: roaming}, Profile: profile,
		Added: []string{build, filepath.Join(planted, "ComfyUI_windows_portable"), filepath.Dir(portable)}}.find()
	var got []string
	for _, host := range found {
		got = append(got, host.Kind+" "+host.Base+" "+map[bool]string{true: "connected", false: "-"}[host.Connected]+" "+map[bool]string{true: "marked", false: "-"}[host.Marked])
	}
	want := []string{
		kindPortable + " " + forged + " connected -",
		kindPortable + " " + portable + " connected -",
		kindDesktop + " " + desktop + " - -",
		kindComfyDesktop + " " + filepath.Join(installed, "ComfyUI") + " - -",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Discovery and host.add open no folder off a local fixed drive: a UNC
// path, a \\?\ or \\.\ device path and a mapped network drive are passed
// over, from the added record and from ComfyUI Desktop's settings alike.
// host.add takes a folder only on the person's call.
func TestDiscoveryAndAddKeepToLocalFixedDrives(t *testing.T) {
	root := t.TempDir()
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	own := portableCopy(t, filepath.Join(root, "one"), "connector")
	network := `Z:\ComfyUI_windows_portable`
	previous := driveType
	driveType = func(root string) uint32 {
		if strings.EqualFold(root, `Z:\`) {
			return windows.DRIVE_REMOTE
		}
		return previous(root)
	}
	t.Cleanup(func() { driveType = previous })
	offLocal := []string{`\\server\share\ComfyUI_windows_portable`, `\\?\` + filepath.Dir(own), `\\.\` + filepath.Dir(own), network, `relative\ComfyUI`}
	for _, path := range offLocal {
		if localFixedPath(path) {
			t.Errorf("%s reads local and fixed", path)
		}
		if _, _, ok := portableHost(path); ok {
			t.Errorf("%s was opened as a ComfyUI", path)
		}
	}
	if !localFixedPath(own) {
		t.Fatal("the test's own folder reads off a fixed drive")
	}
	writeFixture(t, addedHostsFile(folders.Local), `{"folders":["`+jsonPath(offLocal[0])+`","`+jsonPath(network)+`","`+jsonPath(filepath.Dir(own))+`"]}`)
	if added := readAddedHosts(folders.Local); !slices.Equal(added, []string{filepath.Dir(own)}) {
		t.Fatalf("the added record reads %v", added)
	}
	writeFixture(t, filepath.Join(folders.Roaming, "ComfyUI", "config.json"), `{"basePath":"\\\\server\\share\\ComfyUI"}`)
	if _, ok := settingsHost(filepath.Join(folders.Roaming, "ComfyUI", "config.json"), "basePath"); ok {
		t.Fatal("a settings file naming a share found a ComfyUI")
	}
	i, _ := fixtureIntegration(t, own, folders)
	if answer := ask(t, i, maintenanceRequest{Op: "add", Folder: filepath.Dir(own)}); answer.Outcome != "unsupported" || answer.Reason != "app:by_person" {
		t.Fatalf("an agent's host.add: %+v", answer)
	}
	for _, path := range offLocal[:4] {
		if answer := ask(t, i, maintenanceRequest{Op: "add", Folder: path, ByPerson: true}); answer.Outcome != "invalid" || answer.Reason != "app:folder" {
			t.Fatalf("host.add of %s: %+v", path, answer)
		}
	}
}

func TestHostConnectNeedsThePersonAndAddsOnlyMissingFiles(t *testing.T) {
	root := t.TempDir()
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	own := portableCopy(t, filepath.Join(root, "one"), "connector v2")
	writeFixture(t, filepath.Join(own, "custom_nodes", nodeFolder, "oa_native_host.py"), "adapter v2")
	writeFixture(t, filepath.Join(own, "custom_nodes", nodeFolder, "oa_client", "abstraction", "ipc.py"), "ipc v2")
	writeFixture(t, filepath.Join(own, "custom_nodes", nodeFolder, "helper", "python.exe"), "generated")
	other := portableCopy(t, filepath.Join(root, "two"), "connector v2")
	added := filepath.Join(other, "custom_nodes", nodeFolder, "my-notes.txt")
	writeFixture(t, added, "mine")
	i, registered := fixtureIntegration(t, own, folders, filepath.Dir(own), filepath.Dir(other))
	if answer := ask(t, i, maintenanceRequest{Op: "connect", Host: hostID(other)}); answer.Outcome != "unsupported" || answer.Reason != "app:by_person" || answer.Detail == "" {
		t.Fatalf("an agent's connect of an unmarked copy: %+v", answer)
	}
	if raw, _ := os.ReadFile(hostConnector(other)); string(raw) != "connector v2" || len(*registered) != 0 {
		t.Fatal("a refused connect changed the copy or registered it")
	}

	// A junction planted inside the copy's node pack points outside it.
	outside := filepath.Join(root, "outside")
	writeFixture(t, filepath.Join(outside, "abstraction", "ipc.py"), "outside")
	junction(t, filepath.Join(other, "custom_nodes", nodeFolder, "oa_client"), outside)
	if answer := ask(t, i, maintenanceRequest{Op: "connect", Host: hostID(other), ByPerson: true}); answer.Outcome != "unknown" || answer.Reason != "app:files" {
		t.Fatalf("a connect through a planted junction: %+v", answer)
	}
	if raw, _ := os.ReadFile(filepath.Join(outside, "abstraction", "ipc.py")); string(raw) != "outside" || len(*registered) != 0 {
		t.Fatal("the connect wrote through the junction or registered")
	}
	if raw, _ := os.ReadFile(hostConnector(other)); string(raw) != "connector v2" {
		t.Fatal("a refused connect wrote part of the node pack")
	}
	if err := os.Remove(filepath.Join(other, "custom_nodes", nodeFolder, "oa_client")); err != nil {
		t.Fatal(err)
	}

	answer := ask(t, i, maintenanceRequest{Op: "connect", Host: hostID(other), ByPerson: true})
	if answer.Outcome != "applied" {
		t.Fatalf("the person's connect: %+v", answer)
	}
	for file, want := range map[string]string{hostConnector(other): "connector v2", added: "mine",
		filepath.Join(other, "custom_nodes", nodeFolder, "oa_native_host.py"): "adapter v2"} {
		if raw, err := os.ReadFile(file); err != nil || string(raw) != want {
			t.Fatalf("%s holds %q %v, not %q", file, raw, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(other, "custom_nodes", nodeFolder, "helper")); !os.IsNotExist(err) {
		t.Fatal("the generated interpreter copy was copied", err)
	}
	if !slices.Equal(*registered, []string{hostConnector(other)}) {
		t.Fatalf("registered %v", *registered)
	}
	if kept := readKept(folders.Local, hostID(other)); kept.Previous != "" {
		t.Fatalf("placement created an Undo image: %+v", kept)
	}
	if answer := ask(t, i, maintenanceRequest{Op: "connect", Host: "host-0000000000000000", ByPerson: true}); answer.Outcome != "not_found" || answer.Reason != "app:host" {
		t.Fatalf("an unknown copy: %+v", answer)
	}

	// The copy's whole custom_nodes folder a junction: refused, unchanged.
	third := filepath.Join(root, "three", "ComfyUI")
	writeFixture(t, filepath.Join(third, "main.py"), "")
	elsewhere := filepath.Join(root, "elsewhere-nodes")
	writeFixture(t, filepath.Join(elsewhere, "keep.txt"), "")
	junction(t, filepath.Join(third, "custom_nodes"), elsewhere)
	i.finder = func() hostFinder { return hostFinder{Folders: folders, Added: []string{third}} }
	if answer := ask(t, i, maintenanceRequest{Op: "connect", Host: hostID(third), ByPerson: true}); answer.Outcome != "not_found" || answer.Reason != "app:host" {
		t.Fatalf("a connect into a junction: %+v", answer)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, nodeFolder)); !os.IsNotExist(err) {
		t.Fatal("the connect wrote through the copy's junction", err)
	}
}

func TestHostConnectRefusesBeforeDiscoveryAndLeavesOAPlacedHostsAlone(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, "Local")
	own := portableCopy(t, filepath.Join(root, "one"), "connector")
	i, registered := fixtureIntegration(t, own, accountFolders{Local: local})
	i.finder = func() hostFinder {
		t.Fatal("an agent call reached host discovery")
		return hostFinder{}
	}
	if _, err := i.connect(t.Context(), hostID(own), false); !errors.Is(err, refuseByPersonConnect) {
		t.Fatalf("agent connect: %v", err)
	}
	for _, path := range []string{oaBuildNativeRoot, oaBuildPortableRoot} {
		base := portableCopy(t, filepath.Join(local, path, "archive"), "connector")
		i.finder = func() hostFinder {
			return hostFinder{Folders: i.folders, Added: []string{base}}
		}
		if _, err := i.connect(t.Context(), hostID(base), true); !errors.Is(err, refuseNoHost) {
			t.Fatalf("OA-placed Connect: %v", err)
		}
		if raw, err := os.ReadFile(hostConnector(base)); err != nil || string(raw) != "connector" {
			t.Fatalf("OA-placed connector bytes %q, err %v", raw, err)
		}
	}
	if len(*registered) != 0 {
		t.Fatalf("registered %v", *registered)
	}
}

func TestHostConnectPlacementDoesNotStartAfterCancellation(t *testing.T) {
	root := t.TempDir()
	folders := accountFolders{Local: filepath.Join(root, "Local")}
	own := portableCopy(t, filepath.Join(root, "source"), "connector")
	target := portableCopy(t, filepath.Join(root, "target"), "connector")
	path := hostConnector(target)
	writeFixture(t, filepath.Join(filepath.Dir(hostConnector(own)), "extra.py"), "# node pack")
	i, _ := fixtureIntegration(t, own, folders, filepath.Dir(target))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	verify := i.verify
	i.verify = func(file *os.File) identity.Code {
		code := verify(file)
		if file.Name() == path {
			cancel()
		}
		return code
	}
	i.start = func(context.Context, *heldImage) (registration, error) {
		t.Fatal("canceled registration reached the starter")
		return registration{}, nil
	}
	effects, err := i.serve(ctx, maintenanceRequest{Op: "connect", Host: hostID(target), ByPerson: true})
	if !errors.Is(err, context.Canceled) || effects != nil {
		t.Fatalf("connect after cancellation: effects %v, error %v", effects, err)
	}
	if raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), "extra.py")); err != nil || string(raw) != "# node pack" {
		t.Fatalf("completed placement lost an added file: %q, error %v", raw, err)
	}
}

// host.use runs only a connector held without write or delete sharing
// whose bytes are this image (an unsigned build) or carry its signer; while
// it runs, the file can be neither written nor renamed. Another image reads
// other_version and runs nothing.
func TestHostUseRunsOnlyAHeldTrustedConnector(t *testing.T) {
	root := t.TempDir()
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	own := portableCopy(t, filepath.Join(root, "one"), "connector")
	same := portableCopy(t, filepath.Join(root, "two"), "connector")
	other := portableCopy(t, filepath.Join(root, "three"), "a program someone planted")
	i, _ := fixtureIntegration(t, own, folders, filepath.Dir(own), filepath.Dir(same), filepath.Dir(other))
	var ran []string
	i.start = func(_ context.Context, held *heldImage) (registration, error) {
		ran = append(ran, held.path)
		if f, err := os.OpenFile(held.path, os.O_WRONLY, 0); err == nil {
			_ = f.Close()
			t.Error("the held connector opened for writing")
		}
		if err := os.Rename(held.path, held.path+".moved"); err == nil {
			t.Error("the held connector was renamed")
		}
		return registration{Outcome: "applied"}, nil
	}
	if answer := ask(t, i, maintenanceRequest{Op: "use", Host: hostID(other)}); answer.Outcome != "conflict" || answer.Reason != "app:other_version" {
		t.Fatalf("use of another image: %+v", answer)
	}
	if answer := ask(t, i, maintenanceRequest{Op: "use", Host: hostID(same)}); answer.Outcome != "applied" {
		t.Fatalf("use of this image: %+v", answer)
	}
	if !slices.Equal(ran, []string{hostConnector(same)}) {
		t.Fatalf("ran %v", ran)
	}
	// A signed build trusts another image with its own signer.
	i.self = identity.Code{Trusted: true, Subject: "CN=Fixture", Issuer: "CN=Fixture CA"}
	i.verify = func(*os.File) identity.Code { return i.self }
	if answer := ask(t, i, maintenanceRequest{Op: "use", Host: hostID(other)}); answer.Outcome != "applied" || len(ran) != 2 {
		t.Fatalf("use of an image with this signer: %+v %v", answer, ran)
	}
}

func TestHostUseReportsMovePendingInIntegration(t *testing.T) {
	root := t.TempDir()
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	own := portableCopy(t, filepath.Join(root, "one"), "connector")
	same := portableCopy(t, filepath.Join(root, "two"), "connector")
	i, _ := fixtureIntegration(t, own, folders, filepath.Dir(own), filepath.Dir(same))
	i.start = func(context.Context, *heldImage) (registration, error) {
		return registration{Outcome: "applied", Reason: "move_pending"}, nil
	}
	result := ask(t, i, maintenanceRequest{Op: "use", Host: hostID(same)})
	if result.Outcome != "applied" {
		t.Fatalf("request to use: %+v", result)
	}
	registered, ok := result.Effects["registration"].(map[string]any)
	if !ok || registered["reason"] != "move_pending" {
		t.Fatalf("registration: %+v", result.Effects["registration"])
	}
	seen := func(f fact) bool {
		return f.ID == "move" && f.On && f.Label == "Last request to switch copies" &&
			f.Value == "Switch requested. Any confirmation appears in Questions."
	}
	if !slices.ContainsFunc(result.Facts, seen) || !slices.ContainsFunc(ask(t, i, maintenanceRequest{Op: "state"}).Facts, seen) {
		t.Fatalf("missing request in integration: %+v", result.Facts)
	}
	i.start = func(context.Context, *heldImage) (registration, error) {
		return registration{Outcome: "applied"}, nil
	}
	result = ask(t, i, maintenanceRequest{Op: "use", Host: hostID(same)})
	if result.Outcome != "applied" || slices.ContainsFunc(result.Facts, seen) {
		t.Fatalf("request after confirmation: %+v", result)
	}
}

// The held connector starts while the hold lasts: this test binary, copied
// as a connector, answers its register-self.
func TestAHeldConnectorRunsThroughItsHold(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	connector := filepath.Join(t.TempDir(), "comfyui-connector.exe")
	if err := os.WriteFile(connector, raw, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OA_STANDIN_REGISTER", "1")
	held, err := holdImage(connector, func(*os.File) identity.Code { return identity.Code{} })
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	answer, err := registerHeldConnector(context.Background(), held)
	if err != nil || answer.Outcome != "applied" {
		t.Fatalf("register-self through the hold: %+v %v", answer, err)
	}
}

// A change answers accepted with a ticket at once and runs beside the
// control channel: a state request answers while it runs, a second change
// reads busy, and the result request reads the outcome once it is done.
func TestAChangeIsAnsweredWithATicket(t *testing.T) {
	root := t.TempDir()
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	own := portableCopy(t, filepath.Join(root, "one"), "connector")
	i, _ := fixtureIntegration(t, own, folders, filepath.Dir(own))
	release := make(chan struct{})
	i.start = func(context.Context, *heldImage) (registration, error) {
		<-release
		return registration{Outcome: "applied"}, nil
	}
	send := func(request maintenanceRequest) maintenanceAnswer {
		raw, _ := json.Marshal(request)
		var answer maintenanceAnswer
		if err := json.Unmarshal(i.handle(raw), &answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	started := send(maintenanceRequest{Op: "use", Host: hostID(own)})
	if started.Outcome != "accepted" || started.Ticket == "" || started.Hosts != nil {
		t.Fatalf("the change's start: %+v", started)
	}
	if state := send(maintenanceRequest{Op: "state"}); state.Outcome != "applied" || len(state.Hosts) != 1 {
		t.Fatalf("state while the change runs: %+v", state)
	}
	if busy := send(maintenanceRequest{Op: "undo", ByPerson: true}); busy.Outcome != "conflict" || busy.Reason != "app:busy" {
		t.Fatalf("a second change: %+v", busy)
	}
	if running := send(maintenanceRequest{Op: "result", Ticket: started.Ticket}); running.Outcome != "accepted" {
		t.Fatalf("the result while it runs: %+v", running)
	}
	close(release)
	answer := ask(t, i, maintenanceRequest{Op: "result", Ticket: started.Ticket})
	for deadline := time.Now().Add(testWait(t)); answer.Outcome == "accepted" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		answer = send(maintenanceRequest{Op: "result", Ticket: started.Ticket})
	}
	if answer.Outcome != "applied" || len(answer.Hosts) != 1 {
		t.Fatalf("the change's result: %+v", answer)
	}
	if stale := send(maintenanceRequest{Op: "result", Ticket: "999"}); stale.Outcome != "unknown" || stale.Reason != "app:ticket" {
		t.Fatalf("an unknown ticket: %+v", stale)
	}
}

// Undo is off: with a kept previous image and an unproved side file present,
// the person's Undo refuses with app:undo_off, changes no file and registers
// nothing.
func TestIntegrationUndoKeepsPreviousFixtureAndUnprovedSideFile(t *testing.T) {
	root := t.TempDir()
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	own := portableCopy(t, filepath.Join(root, "one"), "connector v1")
	first, _ := fixtureIntegration(t, own, folders)
	first.noteRunningImage()
	writeFixture(t, hostConnector(own), "connector v2")
	writeFixture(t, hostConnector(own)+".replaced", "file with no recorded owner")
	second, registered := fixtureIntegration(t, own, folders)
	second.noteRunningImage()
	kept := keptFolder(folders.Local, hostID(own))
	if record := readKept(folders.Local, hostID(own)); record.Current != digestOf("connector v2") || record.Previous != digestOf("connector v1") {
		t.Fatalf("the kept connectors after the update: %+v", record)
	}
	keptBefore, hostBefore := archiveTreeSnapshot(t, kept), archiveTreeSnapshot(t, own)
	if answer := ask(t, second, maintenanceRequest{Op: "undo"}); answer.Outcome != "unsupported" || answer.Reason != "app:by_person" {
		t.Fatalf("an agent's Undo: %+v", answer)
	}
	if answer := ask(t, second, maintenanceRequest{Op: "undo", ByPerson: true}); answer.Outcome != "unsupported" || answer.Reason != "app:undo_off" {
		t.Fatalf("the person's Undo while Undo is off: %+v", answer)
	}
	if len(*registered) != 0 || !slices.Equal(keptBefore, archiveTreeSnapshot(t, kept)) ||
		!slices.Equal(hostBefore, archiveTreeSnapshot(t, own)) {
		t.Fatal("a refused Undo changed files or registered")
	}
}

// appContext is one context row app_contexts lists: its ContextRef and its
// current revision.
func appContext(t *testing.T, session *mcp, name string) (map[string]any, string) {
	t.Helper()
	for _, row := range session.tool("app_contexts", map[string]any{})["contexts"].([]any) {
		entry := row.(map[string]any)
		if ref, ok := entry["context"].(map[string]any); ok && ref["context"] == name {
			revision, _ := entry["revision"].(string)
			return ref, revision
		}
	}
	t.Fatalf("no %s context", name)
	return nil, ""
}

// appEntities reads every entity of one context, page by page.
func appEntities(t *testing.T, session *mcp, ref map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	cursor := ""
	for page := 0; page < 8; page++ {
		read := session.tool("app_read", map[string]any{"context": ref, "entities": []any{}, "cursor": cursor, "limit": 64})
		if read["outcome"] != "page" {
			t.Fatalf("app_read: %v", read)
		}
		for _, entity := range read["entities"].([]any) {
			out = append(out, entity.(map[string]any))
		}
		cursor, _ = read["cursor"].(string)
		if cursor == "" {
			return out
		}
	}
	t.Fatal("app_read did not end")
	return nil
}

// appCommand calls one command in the context at its current revision; a
// person's call carries by_person in _meta, as the gateway sends the bound
// Panel's call (FAC-M9).
func appCommand(t *testing.T, session *mcp, context, command string, arguments map[string]any, key string, byPerson bool) map[string]any {
	t.Helper()
	ref, revision := appContext(t, session, context)
	params := map[string]any{"name": command, "arguments": map[string]any{"context": ref, "arguments": arguments, "mode": "apply",
		"expected_revision": revision, "idempotency_key": key}}
	if byPerson {
		params["_meta"] = map[string]any{"org.openabstractions/appmodel": map[string]any{"by_person": true}}
	}
	reply := session.call("tools/call", params)
	result, _ := reply["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("%s: %v", command, reply)
	}
	var value map[string]any
	if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &value); err != nil {
		t.Fatalf("%s: %v", command, reply)
	}
	return value
}

// The helper's contexts through the real App Model core: the adapter
// (node/oa_native_host.py with the SDK the node pack carries and the
// application-model library) lists two fixture ComfyUI copies as two host
// entities in the hosts context; host.use with one entity id asks that
// copy's connector to register; an agent's host.connect of an unmarked copy
// reads unsupported with the helper's reason, and the person's call through
// OA's Panel connects it. The integration context carries its four facts.
func TestTheAdapterListsTheHostsAndUseActivatesOne(t *testing.T) {
	python := pythonProgram(t)
	library := testAppModelLibrary(t)
	// The actual SDK tree includes long member names. Give the fixture the
	// same ordinary Win32 path budget as a short installed ComfyUI folder.
	root, err := os.MkdirTemp("", "oa-comfy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	folders := accountFolders{Local: filepath.Join(root, "Local"), Roaming: filepath.Join(root, "Roaming")}
	own := portableCopy(t, filepath.Join(root, "one"), "connector")
	other := portableCopy(t, filepath.Join(root, "two"), "connector")
	i, registered := fixtureIntegration(t, own, folders, filepath.Dir(own), filepath.Dir(other))
	install := i.install
	install.Python = python
	adapterNodePack(t, install.Node)
	h, _ := testHost(t, install, filepath.Join(root, listeningName))
	startup := newNativeStartup(h.run)
	defer startup.close()
	startup.maintain = i.handle
	session := startAdapter(t, h, install, startup, library).session

	hostsRef, _ := appContext(t, session, "hosts")
	hosts := appEntities(t, session, hostsRef)
	ids := map[string]map[string]any{}
	for _, entity := range hosts {
		if entity["kind"] != "host" {
			t.Fatalf("a hosts entity of kind %v", entity["kind"])
		}
		ids[entity["id"].(string)] = entity["properties"].(map[string]any)
	}
	if len(hosts) != 2 || ids[hostID(own)] == nil || ids[hostID(other)] == nil {
		t.Fatalf("the hosts context lists %v", hosts)
	}
	if p := ids[hostID(other)]; p["folder"] != other || p["connected"] != true || p["marked"] != false || p["kind"] != kindPortable {
		t.Fatalf("the second copy reads %v", p)
	}
	integrationRef, _ := appContext(t, session, "integration")
	var facts []string
	for _, entity := range appEntities(t, session, integrationRef) {
		facts = append(facts, entity["id"].(string))
	}
	slices.Sort(facts)
	if !slices.Equal(facts, []string{"connected", "installed", "restart", "update"}) {
		t.Fatalf("the integration context lists %v", facts)
	}

	used := appCommand(t, session, "hosts", "host.use", map[string]any{"host": hostID(other)}, "use-1", false)
	if used["outcome"] != "applied" || !slices.Equal(*registered, []string{hostConnector(other)}) {
		t.Fatalf("host.use: %v, registered %v", used, *registered)
	}
	refused := appCommand(t, session, "hosts", "host.connect", map[string]any{"host": hostID(other)}, "connect-1", false)
	if refused["outcome"] != "unsupported" || refused["reason"] != "app:by_person" {
		t.Fatalf("an agent's host.connect of an unmarked copy: %v", refused)
	}
	if len(*registered) != 1 {
		t.Fatalf("a refused connect registered %v", *registered)
	}
	connected := appCommand(t, session, "hosts", "host.connect", map[string]any{"host": hostID(other)}, "connect-2", true)
	if connected["outcome"] != "applied" || len(*registered) != 2 || (*registered)[1] != hostConnector(other) {
		t.Fatalf("the person's host.connect: %v, registered %v", connected, *registered)
	}
	if _, err := os.Stat(filepath.Join(other, "custom_nodes", nodeFolder, adapterMember)); err != nil {
		t.Fatal("the person's connect placed no node pack:", err)
	}
	undo := appCommand(t, session, "integration", "integration.undo", map[string]any{}, "undo-1", false)
	if undo["outcome"] != "unsupported" || undo["reason"] != "app:by_person" {
		t.Fatalf("an agent's integration.undo: %v", undo)
	}
}
