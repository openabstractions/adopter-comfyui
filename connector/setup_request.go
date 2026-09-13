package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	applications "github.com/openabstractions/abstraction-facade/go/abstraction/facade/applications"
)

// The ComfyUI installer's first-run question is OpenAbstractions' own setup
// question, asked for this app (ruling 2026-11-28 adopters-declared-only
// 1.7). install-finish records the request here; the owned host sends it
// through applications@3 RequestSetup once the person has kept the
// connector, whose manifest declares the image ModelNeed:
//
//	%LOCALAPPDATA%\OpenAbstractions\ComfyUI\setup-request.json
//	{"use": "image"}
const setupRequestName = "setup-request.json"

// setupRequestUse is the use ComfyUI asks for: the account's picture model.
const setupRequestUse = "image"

type pendingSetupRequest struct {
	Use string `json:"use"`
}

// setupRequestFile is the pending request's place under %LOCALAPPDATA%.
func setupRequestFile(local string) string {
	return filepath.Join(local, "OpenAbstractions", "ComfyUI", setupRequestName)
}

// recordSetupRequest writes the pending request for use, replacing an
// earlier one.
func recordSetupRequest(path, use string) error {
	raw, err := json.Marshal(pendingSetupRequest{Use: use})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp := path + ".new"
	if err := os.WriteFile(temp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

// setupRequester is the applications@3 call the owned host makes.
type setupRequester interface {
	RequestSetup(use string) (applications.SetupResult, error)
}

// sendSetupRequest sends the pending request, if any. The runtime's answer
// settles it, and the file is removed, unless the runtime could not take
// it yet: forbidden (the connector is not kept yet, or lacks the ask
// right) and unavailable keep the request for the host's next start. sent
// is false when no request was pending.
func sendSetupRequest(path string, app setupRequester) (result applications.SetupResult, sent bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return applications.SetupResult{}, false, nil
	}
	if err != nil {
		return applications.SetupResult{}, false, err
	}
	var pending pendingSetupRequest
	if err := json.Unmarshal(raw, &pending); err != nil || pending.Use == "" {
		// An unreadable request asks for nothing; the next install writes
		// it again.
		return applications.SetupResult{}, false, errors.Join(errors.New("unreadable setup request"), os.Remove(path))
	}
	result, err = app.RequestSetup(pending.Use)
	if err != nil {
		return result, true, err
	}
	switch result.Outcome {
	case applications.SetupOutcomeForbidden, applications.SetupOutcomeUnavailable:
		return result, true, nil
	}
	return result, true, os.Remove(path)
}
