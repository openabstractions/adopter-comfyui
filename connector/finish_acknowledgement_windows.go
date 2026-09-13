//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	cas "github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-facade/go/programfiles"
	"github.com/openabstractions/abstraction-identity/fileid"
)

const (
	finishAcknowledgementFile = "finish-acknowledgement.json"
	finishPending             = "pending"
	finishApplied             = "applied"
)

var errFinishAcknowledged = errors.New("Connect ComfyUI from OpenAbstractions.")

// The record changes through the held folder (CAS-L3): its lock, the record
// and the staged file open relative to dir and follow no link.
type finishAcknowledgement struct {
	folder *programfiles.Hold
	dir    fileid.Handle
	key    string
	// upgrade is an automatic Finish on a host this install already
	// registered: the replacement plan runs, and the record stays applied.
	upgrade bool
}

// Finish holds the host base via its custom_nodes parent while this record is
// in use. The key follows that folder when its name changes or a newer fixed
// package would otherwise try to register it again.
func (s finishSteps) finishAcknowledgement(ctx context.Context, base string) (*finishAcknowledgement, error) {
	dir := integrationFolder(s.folders.Local)
	folder, err := holdFinishFolder(s.folders.Local, dir)
	if err != nil {
		return nil, errFinishAcknowledged
	}
	held, err := folder.Handle(ctx)
	if err != nil {
		return nil, errors.Join(errFinishAcknowledged, folder.Release())
	}
	a := &finishAcknowledgement{folder: folder, dir: held}
	a.key, err = packDirectoryKey(ctx, base)
	if err != nil {
		return nil, errors.Join(err, a.release())
	}
	keys, err := a.read(ctx)
	if err != nil {
		return nil, errors.Join(errFinishAcknowledged, a.release())
	}
	switch keys[a.key] {
	case "":
	case finishApplied:
		// The same folder with the registration this install recorded
		// upgrades (ruling 2026-12-06 comfy-plugin-upgrade). Any other
		// owner or registration still refuses.
		if !s.registeredHere(base) {
			return nil, errors.Join(errFinishAcknowledged, a.release())
		}
		a.upgrade = true
	default:
		return nil, errors.Join(errFinishAcknowledged, a.release())
	}
	return a, nil
}

// registeredHere is whether installed.json names this host's pack and the
// connector it holds now: the registration this install made.
func (s finishSteps) registeredHere(base string) bool {
	raw, err := readBounded(installedFile(s.folders.Local), recordLimit)
	if err != nil {
		return false
	}
	var record installedRecord
	if json.Unmarshal(raw, &record) != nil || record.Connector == "" ||
		!strings.EqualFold(record.Node, filepath.Join(base, "custom_nodes", nodeFolder)) {
		return false
	}
	held, err := holdImage(hostConnector(base), s.verify)
	if err != nil {
		return false
	}
	defer held.Close()
	return held.digest == record.Connector
}

func (a *finishAcknowledgement) release() error {
	return errors.Join(a.dir.Close(), a.folder.Release())
}

// Make the fixed account record folder one component at a time under a held
// parent. Existing folders stay as they are.
func holdFinishFolder(local, dir string) (*programfiles.Hold, error) {
	folder, err := programfiles.HoldDirectory(dir)
	if !errors.Is(err, fs.ErrNotExist) || dir == local {
		return folder, err
	}
	parent, err := holdFinishFolder(local, filepath.Dir(dir))
	if err != nil {
		return nil, err
	}
	defer parent.Release()
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return programfiles.HoldDirectory(dir)
}

func (a *finishAcknowledgement) read(ctx context.Context) (map[string]string, error) {
	raw, err := cas.ReadLimitAt(ctx, a.dir, finishAcknowledgementFile, recordLimit)
	if err != nil {
		return nil, err
	}
	return finishAcknowledgedHosts(raw)
}

func finishAcknowledgedHosts(raw []byte) (map[string]string, error) {
	if raw == nil {
		return make(map[string]string), nil
	}
	var keys map[string]string
	if err := json.Unmarshal(raw, &keys); err != nil || keys == nil {
		return nil, errFinishAcknowledged
	}
	for key, state := range keys {
		if key == "" || (state != finishPending && state != finishApplied) {
			return nil, errFinishAcknowledged
		}
	}
	return keys, nil
}

// claim reserves the only automatic register attempt. No path removes a
// pending entry because a lost child reply cannot prove that nothing changed.
func (a *finishAcknowledgement) claim(ctx context.Context) error {
	return a.change(ctx, "", finishPending)
}

func (a *finishAcknowledgement) complete(ctx context.Context) error {
	return a.change(ctx, finishPending, finishApplied)
}

func (a *finishAcknowledgement) change(ctx context.Context, before, after string) error {
	return cas.ChangeLimitAt(ctx, a.dir, finishAcknowledgementFile, recordLimit, func(raw []byte) ([]byte, error) {
		keys, err := finishAcknowledgedHosts(raw)
		if err != nil || keys[a.key] != before {
			return nil, errFinishAcknowledged
		}
		keys[a.key] = after
		return json.Marshal(keys)
	})
}
