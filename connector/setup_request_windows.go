//go:build windows

package main

import (
	"context"

	facade "github.com/openabstractions/abstraction-facade/go"
	applications "github.com/openabstractions/abstraction-facade/go/abstraction/facade/applications"
)

// sendPendingSetupRequest sends the installer's pending setup request under
// this connector's own program, within the host's lifetime, and logs the
// runtime's answer.
func sendPendingSetupRequest(ctx context.Context, local string, events *nativeEvents) {
	path := setupRequestFile(local)
	if !regularFile(path) {
		return
	}
	binding, err := facade.Discover().ResolveService(ctx, "abstraction.facade/applications@3", facade.Requirements{Scope: facade.ScopeLocal})
	if err != nil {
		events.log(nativeLevelInfo, "setup request: "+err.Error(), nil)
		return
	}
	result, sent, err := sendSetupRequest(path, applications.NewApplicationsClient(binding.Transport().WithContext(ctx)))
	switch {
	case err != nil:
		events.log(nativeLevelInfo, "setup request: "+err.Error(), nil)
	case sent:
		events.log(nativeLevelInfo, "setup request: "+result.Outcome.String()+" "+result.Reason, nil)
	}
}
