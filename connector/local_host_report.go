package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"syscall"
	"time"

	"github.com/openabstractions/abstraction-facade/go-core/bootstrap"
	"github.com/openabstractions/abstraction-facade/go/abstraction/facade/applications"
	"github.com/openabstractions/abstraction-facade/go/client"
	"github.com/openabstractions/abstraction-identity/listen"
)

const localHostReportInterval = 10 * time.Second

// reportLocalHost reports the kept backend's listener on its own verified
// connection. Cancel ctx when the listener stops. The runtime withdraws the
// declaration on disconnect or when the kept registration changes. The
// same live backend can report again after a transient refusal.
func reportLocalHost(ctx context.Context, machine *client.Machine, host applications.LocalHostDeclaration, interval time.Duration) error {
	for ctx.Err() == nil {
		retry, err := reportLocalHostSession(ctx, machine, host, interval)
		if !retry {
			if canceled := ctx.Err(); canceled != nil {
				return canceled
			}
			return err
		}
		if err := waitLocalHostReport(ctx, interval); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func reportLocalHostSession(ctx context.Context, machine *client.Machine, host applications.LocalHostDeclaration, interval time.Duration) (bool, error) {
	binding, err := machine.ResolveService(ctx, client.ApplicationsV3Contract, client.Requirements{Scope: client.ScopeLocal})
	if err != nil {
		return localHostConnectionInterrupted(err, false), err
	}
	session, err := binding.Transport().WithDefaults(10*time.Second, 0).OpenSession(ctx)
	if err != nil {
		return localHostConnectionInterrupted(err, true), err
	}
	defer session.Close()
	application := applications.NewApplicationsClient(localHostExchange{ctx: ctx, session: session})
	for {
		result, err := application.DeclareLocalHost(host)
		if err != nil {
			return localHostConnectionInterrupted(err, false), err
		}
		if result.Outcome != applications.OutcomeApplied {
			retry := result.Outcome == applications.OutcomeUnavailable ||
				result.Outcome == applications.OutcomeForbidden &&
					(result.Reason == "registration:kept" || strings.HasPrefix(result.Reason, "engine:unverified:"))
			return retry, fmt.Errorf("declare local host: %s %s", result.Outcome.String(), result.Reason)
		}
		if err := waitLocalHostReport(ctx, interval); err != nil {
			return false, err
		}
	}
}

func localHostConnectionInterrupted(err error, openingSession bool) bool {
	if errors.Is(err, listen.ErrServerUntrusted) || errors.Is(err, listen.ErrCallerProofUnmet) || errors.Is(err, bootstrap.ErrActivationRefused) {
		return false
	}
	// A verified resolver can answer just before the local endpoint stops.
	if openingSession && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) {
		return true
	}
	var resolution *client.ResolutionError
	if errors.As(err, &resolution) {
		return resolution.Platform == "" && (resolution.Status == client.RuntimeUnavailable || resolution.Status == client.UpgradeInProgress)
	}
	return listen.CallerClosed(err) || errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded)
}

func waitLocalHostReport(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type localHostExchange struct {
	ctx     context.Context
	session *listen.FrameSession
}

func (s localHostExchange) ExchangeFrame(frame []byte) ([]byte, error) {
	return s.session.ExchangeFrameContext(s.ctx, frame)
}
