package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	applications "github.com/openabstractions/abstraction-facade/go/abstraction/facade/applications"
)

// setupAnswers is the runtime's applications@3 RequestSetup, answering in
// turn and recording the uses asked for.
type setupAnswers struct {
	applications.Applications
	answers []applications.SetupResult
	uses    []string
}

func (s *setupAnswers) RequestSetup(use string) (applications.SetupResult, error) {
	s.uses = append(s.uses, use)
	answer := s.answers[0]
	s.answers = s.answers[1:]
	return answer, nil
}

// install-finish's request reaches the runtime as RequestSetup("image")
// over the applications@3 wire. The request stays while the runtime cannot
// take it yet and is settled by its answer.
func TestTheInstallersSetupRequestIsSentOnceTheRuntimeTakesIt(t *testing.T) {
	path := setupRequestFile(t.TempDir())
	runtime := &setupAnswers{answers: []applications.SetupResult{
		{Outcome: applications.SetupOutcomeForbidden, Reason: "manifest:use:image"},
		{Outcome: applications.SetupOutcomeUnavailable, Reason: "rights"},
		{Outcome: applications.SetupOutcomeAsked},
	}}
	client := applications.NewApplicationsClient(&applications.ApplicationsDispatcher{Handler: runtime})
	if _, sent, err := sendSetupRequest(path, client); sent || err != nil {
		t.Fatalf("no request pending: sent %v, %v", sent, err)
	}
	if err := recordSetupRequest(path, setupRequestUse); err != nil {
		t.Fatal(err)
	}
	var recorded pendingSetupRequest
	if raw, err := os.ReadFile(path); err != nil || json.Unmarshal(raw, &recorded) != nil || recorded.Use != "image" {
		t.Fatalf("recorded %s: %v", raw, err)
	}
	for _, want := range []applications.SetupOutcome{applications.SetupOutcomeForbidden, applications.SetupOutcomeUnavailable} {
		if got, sent, err := sendSetupRequest(path, client); !sent || err != nil || got.Outcome != want || !regularFile(path) {
			t.Fatalf("%v: %+v sent %v, %v; pending %v", want, got, sent, err, regularFile(path))
		}
	}
	if got, sent, err := sendSetupRequest(path, client); !sent || err != nil || got.Outcome != applications.SetupOutcomeAsked || regularFile(path) {
		t.Fatalf("asked: %+v sent %v, %v; pending %v", got, sent, err, regularFile(path))
	}
	if _, sent, _ := sendSetupRequest(path, client); sent || len(runtime.uses) != 3 || runtime.uses[2] != "image" {
		t.Fatalf("after the answer: sent %v, uses %v", sent, runtime.uses)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, sent, err := sendSetupRequest(path, client); sent || err == nil || regularFile(path) {
		t.Fatalf("an unreadable request: sent %v, %v", sent, err)
	}
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
}
