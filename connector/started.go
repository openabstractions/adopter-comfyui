//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/openabstractions/abstraction-facade/go/supervision"
)

// A server OpenAbstractions started for an app is recorded in OA's own
// folder, one file per application:
//
//	%LOCALAPPDATA%\OpenAbstractions\started\<application>.json
//	{"v":1, "application":"comfyui", "title":"ComfyUI",
//	 "started_unix_ms":..., "port":8188,
//	 "processes":[{"pid":N, "created":"<FILETIME>"}, ...]}
//
// It names only the processes the connector started, the launcher first,
// each by its PID and creation time, so a reused PID never matches. The
// runtime's own log names the app whose open started the connector
// (serve/application_owned_start_record.go); the Panel joins the two through
// the launcher's parent, and the Apps page shows the line "ComfyUI is
// running (started by OpenAbstractions for OpenCode)" with Stop while a
// recorded process lives (monitor/app_started.go). Stop calls backend.stop
// as the person (the call's by_person mark), and the connector tells the node over
// the node channel. When Comfy Desktop takes the install over, the connector
// sends the node its takeover over that channel. The node pack ends ComfyUI once its queue is empty
// (node/oa_listening.py AgentStop). After startedStopGrace the Panel, or the
// connector after a takeover, stops each recorded process by PID. The record
// is the only file in the started folder.

// startedStopGrace bounds the wait for the current prompt before a stop by PID.
var startedStopGrace = 5 * time.Minute

type startedProcess = supervision.StartProcess
type startedRecord supervision.StartRecord

func startedFolder(local string) string {
	return filepath.Join(local, "OpenAbstractions", "started")
}

func startedFile(local, application string) string {
	return filepath.Join(startedFolder(local), application+".json")
}

func writeStarted(local string, r startedRecord) error {
	return publishStarted(local, r, liveProcess)
}

func updateStarted(local string, previous, next startedRecord) error {
	return supervision.UpdateStartRecord(startedFile(local, previous.Application),
		supervision.StartRecord(previous), supervision.StartRecord(next))
}

func readStarted(local, application string) (startedRecord, bool) {
	r, ok := supervision.ReadStartRecord(startedFile(local, application), application)
	return startedRecord(r), ok
}

// names reports whether the record names pid with that creation time.
func (r startedRecord) names(pid int, created string) bool {
	return slices.Contains(r.Processes, startedProcess{PID: pid, Created: created})
}

// removeStarted removes the record while it is still the selected launcher
// and server occurrence. A record that names
// another occurrence, or none, belongs to a later start and stays. Any other
// failure returns with its cause, and the record stays for the Panel's
// liveness check.
func removeStarted(local string, selected startedRecord) error {
	err := supervision.PruneStartRecord(context.Background(), startedFile(local, selected.Application),
		supervision.StartRecord(selected), nil)
	if err == nil || errors.Is(err, supervision.ErrStartChanged) {
		return nil
	}
	return fmt.Errorf("the record of the server OpenAbstractions started could not be removed: %w", err)
}
