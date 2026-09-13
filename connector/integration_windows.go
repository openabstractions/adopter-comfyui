//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-facade/go/programfiles"
	identity "github.com/openabstractions/abstraction-identity"
	"golang.org/x/sys/windows"
)

// The helper's integration maintenance (architect ruling 2026-11-28
// adopters-declared-only 1.2 and 1.3). The registered app comfyui, unboxed,
// publishes the contexts integration and hosts and runs host.connect,
// host.use, host.add and integration.undo with the person's own file access;
// it holds no OpenAbstractions operator authority. The adapter forwards each
// call over the control channel ('M', core_windows.go), and this file decides
// it. Connect, add and undo need the person's own call from OA's Panel
// (Call.by_person).
//
// A change runs as one job beside the control channel: the M request that
// starts it is answered at once with a ticket, and the adapter reads the
// outcome with short result requests, so Stop and the other control
// requests are never held behind a copy or a registration.
//
// The helper runs a connector only through a handle that refuses writers,
// renames and deletion, and only when the held bytes are the image this
// process runs or carry its Authenticode signer (heldImage, trusts).

// integration serves one helper's maintenance requests.
type integration struct {
	// install is the ComfyUI this helper serves.
	install comfyInstall
	folders accountFolders
	// executable is this connector's file, running the SHA-256 of the image
	// this process runs and self its signature verdict.
	executable, running string
	self                identity.Code
	// version is the build version, "" for a development build.
	version string
	// finder lists the copies; tests replace it.
	finder func() hostFinder
	// verify gives a held file's signature verdict; start runs a held
	// connector's register-self and answers the runtime's word. Tests
	// replace both.
	verify        func(*os.File) identity.Code
	start         func(ctx context.Context, connector *heldImage) (registration, error)
	events        *nativeEvents
	mu            sync.Mutex
	moveRequested atomic.Bool

	// job is the change running or last run, under jobs.
	jobs   sync.Mutex
	ticket int
	job    *maintenanceJob
}

// maintenanceJob is one change and, once done, its answer.
type maintenanceJob struct {
	ticket string
	done   chan struct{}
	answer maintenanceAnswer
}

// registration is the runtime's answer to a connector's register-self.
type registration struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

// newIntegration is the helper's maintenance for install, run by the image
// at executable.
func newIntegration(install comfyInstall, folders accountFolders, executable string, events *nativeEvents) (*integration, error) {
	i := &integration{install: install, folders: folders, executable: executable, version: buildVersion(), events: events,
		verify: verifyHeld, start: registerHeldConnector}
	if err := i.knowSelf(); err != nil {
		return nil, err
	}
	i.finder = func() hostFinder { return currentHostFinder(i.folders) }
	return i, nil
}

// knowSelf reads the running image's digest and signature verdict.
func (i *integration) knowSelf() error {
	held, err := holdImage(i.executable, i.verify)
	if err != nil {
		return err
	}
	defer held.Close()
	i.running, i.self = held.digest, held.code
	return nil
}

func (i *integration) log(level int64, message string) {
	i.events.log(level, message, nil)
}

// maintenanceRequest is one control 'M' frame from the adapter.
type maintenanceRequest struct {
	Op       string `json:"op"`
	Host     string `json:"host,omitempty"`
	Folder   string `json:"folder,omitempty"`
	ByPerson bool   `json:"by_person,omitempty"`
	Ticket   string `json:"ticket,omitempty"`
}

// fact is one row of the integration context.
type fact struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Value string `json:"value"`
	On    bool   `json:"on"`
}

// maintenanceAnswer answers one request. A change answers accepted with its
// ticket; a result request answers accepted until the change is done.
// Hosts and Facts carry the state after a state request or a finished
// change, and are null otherwise.
type maintenanceAnswer struct {
	Outcome string         `json:"outcome"`
	Reason  string         `json:"reason,omitempty"`
	Detail  string         `json:"detail,omitempty"`
	Ticket  string         `json:"ticket,omitempty"`
	Effects map[string]any `json:"effects,omitempty"`
	Hosts   []comfyHost    `json:"hosts"`
	Facts   []fact         `json:"facts"`
}

// refusal is a command refusal with the application's own reason and its
// fixed sentence. Its outcome is one of the five application outcome words
// (invalid, not_found, conflict, unsupported, exhausted) or unknown, which a
// core passes on only beside an app: reason (FAC-M10, FAC-M11).
type refusal struct{ outcome, reason, detail string }

func (r *refusal) Error() string { return r.outcome + ": " + r.reason }

var (
	refuseByPersonConnect = &refusal{"unsupported", "app:by_person", "Connect this ComfyUI from its page in OpenAbstractions."}
	refuseByPersonAdd     = &refusal{"unsupported", "app:by_person", "Add a ComfyUI folder from ComfyUI's page in OpenAbstractions."}
	refuseByPersonUndo    = &refusal{"unsupported", "app:by_person", "Undo the update from ComfyUI's page in OpenAbstractions."}
	refuseNoHost          = &refusal{"not_found", "app:host", "That ComfyUI is no longer on this computer."}
	refuseNotConnected    = &refusal{"conflict", "app:not_connected", "Connect this ComfyUI first."}
	refuseOtherVersion    = &refusal{"conflict", "app:other_version", "This ComfyUI has another version of the integration. Connect it again first."}
	refuseFolder          = &refusal{"invalid", "app:folder", "This folder has no ComfyUI in it. Choose the ComfyUI_windows_portable folder."}
	refuseTooMany         = &refusal{"exhausted", "app:hosts", "Sixteen added folders are kept. Remove one from the list first."}
	refuseRegistration    = &refusal{"conflict", "app:registration", "OpenAbstractions did not register this ComfyUI."}
	refuseRegistered      = &refusal{"conflict", "app:registered_elsewhere", "Another ComfyUI is connected to OpenAbstractions. Remove ComfyUI in Apps, then connect this one."}
	refuseFiles           = &refusal{"unknown", "app:files", "The integration's files could not be written."}
	refuseBusy            = &refusal{"conflict", "app:busy", "Another change to the integration is running."}
	refuseTicket          = &refusal{"unknown", "app:ticket", "The change is no longer known."}
	refuseUndoOff         = &refusal{"unsupported", "app:undo_off", "Undo is off in this version of OpenAbstractions."}
)

// errUntrustedImage refuses a connector that is neither this image nor
// signed by its signer.
var errUntrustedImage = errors.New("the connector is neither this image nor signed by its signer")

// maintenanceTimeout bounds one change: a copy of the node pack and one
// registration.
const maintenanceTimeout = 5 * time.Minute

// maintenanceAnswerLimit bounds the answer frame.
const maintenanceAnswerLimit = 256 << 10

// handle answers one raw request frame at once: state, a change's start,
// or a change's result.
func (i *integration) handle(raw []byte) []byte {
	var request maintenanceRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var answer maintenanceAnswer
	switch err := decoder.Decode(&request); {
	case err != nil:
		answer = maintenanceAnswer{Outcome: "invalid", Reason: "app:request"}
	case request.Op == "state":
		answer = maintenanceAnswer{Outcome: "applied"}
		answer.Hosts, answer.Facts = i.state()
	case request.Op == "result":
		answer = i.result(request.Ticket)
	case request.Op == "connect" || request.Op == "use" || request.Op == "add" || request.Op == "undo":
		answer = i.begin(request)
	default:
		answer = maintenanceAnswer{Outcome: "invalid", Reason: "app:request"}
	}
	out, err := json.Marshal(answer)
	if err != nil || len(out) > maintenanceAnswerLimit {
		out, _ = json.Marshal(maintenanceAnswer{Outcome: "unknown", Reason: "app:state", Hosts: []comfyHost{}, Facts: []fact{}})
	}
	return out
}

// begin starts one change and answers accepted with its ticket; a change
// while another runs is refused.
func (i *integration) begin(request maintenanceRequest) maintenanceAnswer {
	i.jobs.Lock()
	defer i.jobs.Unlock()
	if i.job != nil {
		select {
		case <-i.job.done:
		default:
			return refusedAnswer(refuseBusy)
		}
	}
	i.ticket++
	job := &maintenanceJob{ticket: strconv.Itoa(i.ticket), done: make(chan struct{})}
	i.job = job
	go func() {
		defer close(job.done)
		ctx, cancel := context.WithTimeout(context.Background(), maintenanceTimeout)
		defer cancel()
		effects, err := i.serve(ctx, request)
		answer := maintenanceAnswer{Outcome: "applied", Effects: effects}
		var refused *refusal
		switch {
		case errors.As(err, &refused):
			answer = refusedAnswer(refused)
		case err != nil:
			i.log(nativeLevelWarn, "ComfyUI's integration "+request.Op+" failed: "+err.Error())
			answer = maintenanceAnswer{Outcome: "unknown", Reason: "app:failed"}
		}
		answer.Hosts, answer.Facts = i.state()
		job.answer = answer
	}()
	return maintenanceAnswer{Outcome: "accepted", Ticket: job.ticket}
}

// result answers a change's outcome once it is done, else accepted.
func (i *integration) result(ticket string) maintenanceAnswer {
	i.jobs.Lock()
	job := i.job
	i.jobs.Unlock()
	if job == nil || job.ticket != ticket {
		return refusedAnswer(refuseTicket)
	}
	select {
	case <-job.done:
		return job.answer
	default:
		return maintenanceAnswer{Outcome: "accepted", Ticket: ticket}
	}
}

func refusedAnswer(r *refusal) maintenanceAnswer {
	return maintenanceAnswer{Outcome: r.outcome, Reason: r.reason, Detail: r.detail}
}

func (i *integration) serve(ctx context.Context, request maintenanceRequest) (map[string]any, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	switch request.Op {
	case "connect":
		return i.connect(ctx, request.Host, request.ByPerson)
	case "use":
		return i.use(ctx, request.Host)
	case "add":
		if !request.ByPerson {
			return nil, refuseByPersonAdd
		}
		host, err := addHost(i.folders.Local, request.Folder)
		switch {
		case errors.Is(err, errNotAComfyFolder):
			return nil, refuseFolder
		case errors.Is(err, errTooManyAdded):
			return nil, refuseTooMany
		case err != nil:
			return nil, err
		}
		return map[string]any{"host": host.ID}, nil
	case "undo":
		return i.undo(ctx, request.ByPerson)
	}
	return nil, &refusal{"invalid", "app:request", ""}
}

// state lists the copies and the integration facts.
func (i *integration) state() ([]comfyHost, []fact) {
	hosts := i.finder().find()
	if hosts == nil {
		hosts = []comfyHost{}
	}
	version := "Development build"
	if i.version != "" {
		version = "Version " + i.version
	}
	facts := []fact{
		{ID: "installed", Label: "Integration", Value: version, On: true},
		{ID: "connected", Label: "Connected ComfyUI", Value: i.install.Base, On: true},
	}
	if i.moveRequested.Load() {
		// The connector observes the request, while Questions owns its answer.
		facts = append(facts, fact{ID: "move", Label: "Last request to switch copies", Value: "Switch requested. Any confirmation appears in Questions.", On: true})
	}
	update := fact{ID: "update", Label: "Update", Value: "Up to date"}
	if installed, ok := i.installedSource(); ok && installed.newer(i.version) && installed.Connector != i.running {
		update.Value, update.On = "Version "+installed.Version+" is ready: select Connect for this ComfyUI", true
	}
	restart := fact{ID: "restart", Label: "Restart", Value: "Not needed"}
	if i.restartNeeded() {
		restart.Value, restart.On = "Restart ComfyUI to use the changed integration", true
	}
	facts = append(facts, update, restart)
	if line := keptLine(i.folders.Local, i.install.Base); line != "" {
		facts = append(facts, fact{ID: "kept", Label: "Changed files", Value: line, On: true})
	}
	return hosts, facts
}

// restartNeeded is whether the connector file differs from the image this
// process runs: an update replaced it.
func (i *integration) restartNeeded() bool {
	digest, err := fileDigest(hostConnector(i.install.Base))
	return err == nil && digest != i.running
}

// hostByID finds one listed copy.
func (i *integration) hostByID(id string) (comfyHost, error) {
	for _, host := range i.finder().find() {
		if host.ID == id {
			return host, nil
		}
	}
	return comfyHost{}, refuseNoHost
}

// trusts is whether a held connector may run: it is the image this process
// runs, or it carries this image's Authenticode signer. An unsigned
// development build trusts only its own digest.
func (i *integration) trusts(held *heldImage) bool {
	return held.digest == i.running || sameSigner(i.self, held.code)
}

// register holds the connector at path, checks it and asks it to register
// itself while the hold lasts. A copy in a fixed placement root is refused.
func (i *integration) register(ctx context.Context, path string) (registration, error) {
	release, err := holdComfyPlacement(i.folders.Local, filepath.Dir(path))
	if err != nil {
		return registration{}, refuseNoHost
	}
	defer release()
	held, err := i.holdRegistrationImage(path)
	if err != nil {
		return registration{}, err
	}
	defer held.Close()
	return i.start(ctx, held)
}

func (i *integration) holdRegistrationImage(path string) (*heldImage, error) {
	held, err := holdImage(path, i.verify)
	if err != nil {
		return nil, err
	}
	if !i.trusts(held) {
		held.Close()
		return nil, errUntrustedImage
	}
	return held, nil
}

// registerPlaced keeps the placement's directory and image proof through
// registration. Use keeps its own route through register.
func (i *integration) registerPlaced(ctx context.Context, path, digest, source string) (registration, error) {
	parent := filepath.Dir(path)
	folder, err := programfiles.HoldDirectory(parent)
	if err != nil {
		return registration{}, err
	}
	defer folder.Release()
	held, err := i.holdRegistrationImage(path)
	if err != nil {
		return registration{}, err
	}
	defer held.Close()
	if held.digest != digest {
		return registration{}, errUntrustedImage
	}
	release, err := holdComfyPlacement(i.folders.Local, parent, source)
	if err != nil {
		return registration{}, refuseNoHost
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return registration{}, err
	}
	return i.start(ctx, held)
}

// connect places the integration in a ComfyUI and asks its connector to
// register itself on the person's call from OA's Panel.
func (i *integration) connect(ctx context.Context, id string, byPerson bool) (map[string]any, error) {
	if !byPerson {
		return nil, refuseByPersonConnect
	}
	host, err := i.hostByID(id)
	if err != nil {
		return nil, err
	}
	custom, err := programfiles.HoldDirectory(filepath.Join(host.Base, "custom_nodes"))
	if err != nil {
		return nil, refuseNoHost
	}
	defer custom.Release()
	if placed, err := oaPlacedHost(i.folders.Local, host.Base); placed || err != nil {
		return nil, refuseNoHost
	}
	source, sourceDigest := i.sourceNode()
	if sourceDigest == "" {
		i.log(nativeLevelWarn, "the integration to place in "+host.Base+" carries no trusted connector")
		return nil, refuseFiles
	}
	sourceFolder, err := programfiles.HoldDirectory(source)
	if err != nil {
		return nil, refuseFiles
	}
	defer sourceFolder.Release()
	if placed, err := oaPlacedHost(i.folders.Local, source); placed || err != nil {
		return nil, refuseFiles
	}
	sourceImage, err := holdImage(filepath.Join(source, "comfyui-connector.exe"), i.verify)
	if err != nil {
		return nil, refuseFiles
	}
	defer sourceImage.Close()
	if !i.trusts(sourceImage) || sourceImage.digest != sourceDigest {
		return nil, refuseFiles
	}
	target := filepath.Join(host.Base, "custom_nodes", nodeFolder)
	var placement packPlacement
	if !sameFolder(source, target) {
		placement, err = copyNodePack(ctx, i.folders.Local, source, host.Base, sourceDigest, i.version)
		if err != nil {
			i.log(nativeLevelWarn, "ComfyUI's integration could not be placed in "+host.Base+": "+err.Error())
			return nil, connectPlacementRefusal(target, err)
		}
		if placement.note != "" {
			i.log(nativeLevelInfo, placement.note)
		}
	}
	answer, err := i.registerPlaced(ctx, hostConnector(host.Base), sourceDigest, source)
	if packCancelled(err) || errors.Is(err, refuseNoHost) {
		return nil, err
	}
	if errors.Is(err, errUntrustedImage) {
		return nil, refuseOtherVersion
	}
	if err != nil {
		i.log(nativeLevelWarn, "ComfyUI's connector in "+host.Base+" did not register: "+err.Error())
		return nil, refuseRegistration
	}
	i.log(nativeLevelInfo, "ComfyUI's integration is connected in "+host.Base)
	answerMap := map[string]any{"host": host.ID, "registration": answer,
		"restart": placement.restart || (host.Base == i.install.Base && i.restartNeeded())}
	if len(placement.kept) != 0 {
		answerMap["kept"] = placement.kept
	}
	return answerMap, nil
}

// use asks a connected copy's connector to register itself as comfyui. The
// runtime keeps one comfyui entry; Keep decides.
func (i *integration) use(ctx context.Context, id string) (map[string]any, error) {
	host, err := i.hostByID(id)
	if err != nil {
		return nil, err
	}
	if !host.Connected {
		return nil, refuseNotConnected
	}
	answer, err := i.register(ctx, hostConnector(host.Base))
	switch {
	case errors.Is(err, refuseNoHost):
		return nil, err
	case errors.Is(err, errUntrustedImage):
		return nil, refuseOtherVersion
	case err != nil:
		i.log(nativeLevelWarn, "ComfyUI's connector in "+host.Base+" did not register: "+err.Error())
		return nil, refuseRegistration
	case answer.Outcome == "applied":
	case answer.Outcome == "forbidden" && answer.Reason == "program":
		return nil, refuseRegistered
	default:
		i.log(nativeLevelWarn, "the runtime answered "+answer.Outcome+" "+answer.Reason+" to the connector in "+host.Base)
		return nil, refuseRegistration
	}
	i.moveRequested.Store(answer.Reason == "move_pending")
	if answer.Reason == "move_pending" {
		i.log(nativeLevelInfo, "OpenAbstractions asked to use the ComfyUI in "+host.Base)
	} else {
		i.log(nativeLevelInfo, "OpenAbstractions uses the ComfyUI in "+host.Base)
	}
	return map[string]any{"host": host.ID, "registration": answer}, nil
}

// sourceNode is the node pack connect copies and its connector's digest:
// the installed integration's when it is newer than this helper's and
// trusted, else this helper's own when its connector is trusted. The digest
// is "" when neither is.
func (i *integration) sourceNode() (string, string) {
	if installed, ok := i.installedSource(); ok && installed.newer(i.version) {
		if placed, err := oaPlacedHost(i.folders.Local, installed.Node); err == nil && !placed {
			return installed.Node, installed.Connector
		}
	}
	parent, err := programfiles.HoldDirectory(i.install.Node)
	if err != nil {
		return i.install.Node, ""
	}
	defer parent.Release()
	if placed, err := oaPlacedHost(i.folders.Local, i.install.Node); placed || err != nil {
		return i.install.Node, ""
	}
	held, err := holdImage(filepath.Join(i.install.Node, "comfyui-connector.exe"), i.verify)
	if err != nil {
		return i.install.Node, ""
	}
	defer held.Close()
	if !i.trusts(held) {
		return i.install.Node, ""
	}
	return i.install.Node, held.digest
}

// installedRecord is the legacy source selection projection of installed.json.
type installedRecord struct {
	Node      string `json:"node"`
	Version   string `json:"version"`
	Connector string `json:"connector_sha256"`
}

func installedFile(local string) string {
	return filepath.Join(integrationFolder(local), "installed.json")
}

// installedSource reads the record. The record lives in a folder the
// account can write, so its connector counts only when the held file is
// this image or carries its signer; ok is false otherwise, for a record of
// another shape and for a node pack off a local fixed drive.
func (i *integration) installedSource() (installedRecord, bool) {
	if i.folders.Local == "" {
		return installedRecord{}, false
	}
	raw, err := readBounded(installedFile(i.folders.Local), recordLimit)
	if err != nil {
		return installedRecord{}, false
	}
	var record installedRecord
	if json.Unmarshal(raw, &record) != nil || !localFixedPath(record.Node) || !versionPattern.MatchString(record.Version) {
		return installedRecord{}, false
	}
	release, err := holdComfyPlacement(i.folders.Local, record.Node)
	if err != nil {
		return installedRecord{}, false
	}
	defer release()
	held, err := holdImage(filepath.Join(record.Node, "comfyui-connector.exe"), i.verify)
	if err != nil {
		return installedRecord{}, false
	}
	defer held.Close()
	if held.digest != record.Connector || !i.trusts(held) {
		return installedRecord{}, false
	}
	return record, true
}

// newer is whether the record's version is later than version; any
// release is later than a development build.
func (r installedRecord) newer(version string) bool {
	if version == "" {
		return true
	}
	return compareVersions(r.Version, version) > 0
}

// compareVersions compares two X.Y.Z versions.
func compareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for n := 0; n < 3 && n < len(as) && n < len(bs); n++ {
		x, _ := strconv.Atoi(as[n])
		y, _ := strconv.Atoi(bs[n])
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// writeInstalled records the integration and its optional file observations.
func writeInstalled(local string, record installedRecord, files map[string]string) error {
	// An older connector reads the same file with recordLimit. A larger
	// optional digest map leaves the legacy receipt shape intact.
	var mapBytes int
	for name, digest := range files {
		mapBytes += len(name) + len(digest)
		if mapBytes > recordLimit {
			files = nil
			break
		}
	}
	receipt := struct {
		installedRecord
		Files map[string]string `json:"files,omitempty"`
	}{installedRecord: record, Files: files}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	if len(raw) > recordLimit && receipt.Files != nil {
		raw, err = json.Marshal(record)
		if err != nil {
			return err
		}
	}
	if len(raw) > recordLimit {
		return errors.New("the installed integration record exceeds its size bound")
	}
	if err := os.MkdirAll(integrationFolder(local), 0o700); err != nil {
		return err
	}
	return cas.ReplaceLimit(installedFile(local), recordLimit, raw)
}

// The connectors the helper keeps for one copy: the image it last ran as,
// current.exe, and the one before, previous.exe. record.json names both
// digests.
type keptConnectors struct {
	Current  string `json:"current,omitempty"`
	Previous string `json:"previous,omitempty"`
}

func keptFolder(local, id string) string {
	return filepath.Join(integrationFolder(local), id)
}

func readKept(local, id string) keptConnectors {
	var kept keptConnectors
	if raw, err := readBounded(filepath.Join(keptFolder(local, id), "record.json"), recordLimit); err == nil {
		_ = json.Unmarshal(raw, &kept)
	}
	return kept
}

func writeKept(local, id string, kept keptConnectors) error {
	raw, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return cas.ReplaceLimit(filepath.Join(keptFolder(local, id), "record.json"), recordLimit, raw)
}

// noteRunningImage records an update to the running connector and keeps
// its earlier observed bytes in the account's own integration folder.
func (i *integration) noteRunningImage() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.folders.Local == "" {
		return
	}
	id := hostID(i.install.Base)
	folder := keptFolder(i.folders.Local, id)
	kept := readKept(i.folders.Local, id)
	if kept.Current == i.running {
		return
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		i.log(nativeLevelWarn, "the ComfyUI connector record could not be kept: "+err.Error())
		return
	}
	current, previous := filepath.Join(folder, "current.exe"), filepath.Join(folder, "previous.exe")
	if kept.Current != "" {
		if digest, err := fileDigest(current); err == nil && digest == kept.Current && plainFileOrAbsent(previous) == nil {
			if err := os.Rename(current, previous); err == nil {
				kept.Previous = kept.Current
			}
		}
		i.log(nativeLevelInfo, "ComfyUI's integration was updated")
	}
	if err := copyFileAtomic(i.executable, current); err != nil {
		i.log(nativeLevelWarn, "the ComfyUI connector could not be kept for Undo: "+err.Error())
		return
	}
	kept.Current = i.running
	if err := writeKept(i.folders.Local, id, kept); err != nil {
		i.log(nativeLevelWarn, "the ComfyUI connector record could not be kept: "+err.Error())
	}
}

// undo is off for 0.9.0 (ruling 2026-12-02 comfy-msi-own-folder): nothing
// proves who made a connector's side file, so Undo refuses before any file
// step, whatever the kept record says.
func (i *integration) undo(_ context.Context, byPerson bool) (map[string]any, error) {
	if !byPerson {
		return nil, refuseByPersonUndo
	}
	return nil, refuseUndoOff
}

// fileDigest is the lowercase hex SHA-256 of a regular file.
func fileDigest(path string) (string, error) {
	f, err := openShared(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// copyFileAtomic copies a regular file through a new staged file, created
// exclusively beside the destination, and a rename.
func copyFileAtomic(from, to string) error {
	in, err := openShared(from)
	if err != nil {
		return err
	}
	defer in.Close()
	staged, err := stageBeside(filepath.Dir(to), filepath.Base(to), in)
	if err != nil {
		return err
	}
	if err := os.Rename(staged, to); err != nil {
		_ = os.Remove(staged)
		return err
	}
	return nil
}

// Files a node pack carries that copyNodePack leaves out: what the node
// pack generates when ComfyUI loads it (extension.json "generated" and
// "generated_folders") and Python's caches.
var (
	generatedNodeFolders = map[string]bool{"helper": true, "__pycache__": true}
	generatedNodeFiles   = map[string]bool{"application-manifest.json": true, "application-manifest.json.tmp": true}
)

// The bounds of one node pack copy.
const (
	nodePackFiles = 20000
	nodePackBytes = 2 << 30
)

type nodePackMember struct {
	rel string
	dir bool
}

// nodePackTree lists the source members shared by copy and the Finish receipt.
func nodePackTree(ctx context.Context, source string) ([]nodePackMember, error) {
	if !localFixedPath(source) {
		return nil, errNotLocal
	}
	var members []nodePackMember
	var total int64
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if path == source {
			if reparse(path) {
				return fmt.Errorf("%s is a link", path)
			}
			return nil
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		name := entry.Name()
		dir := entry.IsDir()
		switch {
		case entry.Type()&fs.ModeSymlink != 0 || entry.Type()&fs.ModeIrregular != 0:
			return fmt.Errorf("%s is a link", rel)
		case dir && generatedNodeFolders[name]:
			return filepath.SkipDir
		case dir && name == replacedFolder && filepath.Dir(rel) == ".":
			return filepath.SkipDir
		case dir:
			if reparse(path) {
				return fmt.Errorf("%s is a link", rel)
			}
		case !entry.Type().IsRegular():
			return fmt.Errorf("%s is not a file", rel)
		case strings.HasSuffix(name, ".staged"):
			// A stage at any depth is never a member (ruling 2026-12-06
			// comfy-plugin-upgrade, test 11).
			return nil
		case filepath.Dir(rel) == "." && (generatedNodeFiles[name] || strings.HasSuffix(name, ".replaced")):
			return nil
		default:
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Size() > nodePackBytes-total {
				return errors.New("the node pack is larger than its bounds")
			}
			total += info.Size()
		}
		if len(members) == nodePackFiles {
			return errors.New("the node pack is larger than its bounds")
		}
		members = append(members, nodePackMember{rel: rel, dir: dir})
		return nil
	})
	return members, err
}

func copyNodePack(ctx context.Context, local, source, base, connectorDigest, version string) (packPlacement, error) {
	members, err := nodePackTree(ctx, source)
	if err != nil {
		return packPlacement{}, err
	}
	return placeNodePack(ctx, local, source, base, members, connectorDigest, version)
}

// reparse is whether path is a junction, symbolic link or other reparse
// point.
func reparse(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return true
	}
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || data.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// registerHeldConnector runs a held connector's register-self (register_
// windows.go) and reads its one answer line. The caller keeps the hold
// until this returns, past CreateProcess. The connector registers only its
// own image; the runtime decides.
func registerHeldConnector(ctx context.Context, held *heldImage) (registration, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, held.path, "register-self")
	cmd.Dir = filepath.Dir(held.path)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	var out bytes.Buffer
	cmd.Stdout = &limitedBuffer{buffer: &out, limit: 4096}
	runErr := cmd.Run()
	return registrationResult(out.String(), runErr)
}

func registrationResult(out string, runErr error) (registration, error) {
	var answer registration
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &answer); err != nil || answer.Outcome == "" {
		if runErr != nil {
			return registration{}, runErr
		}
		return registration{}, errors.New("the connector gave no registration answer")
	}
	if runErr != nil && answer.Outcome == "applied" {
		return registration{}, runErr
	}
	return answer, nil
}

// limitedBuffer keeps at most limit bytes.
type limitedBuffer struct {
	buffer *bytes.Buffer
	limit  int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buffer.Len(); room > 0 {
		if len(p) > room {
			b.buffer.Write(p[:room])
		} else {
			b.buffer.Write(p)
		}
	}
	return len(p), nil
}
