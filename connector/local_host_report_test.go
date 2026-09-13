//go:build windows || linux

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-facade/go/abstraction/facade"
	"github.com/openabstractions/abstraction-facade/go/abstraction/facade/applications"
	"github.com/openabstractions/abstraction-facade/go/client"
	"github.com/openabstractions/abstraction-facade/go/resolution"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
)

var localHostEndpointSequence atomic.Int64

func localHostReportEndpoint(t *testing.T, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\oa-%s-%d-%d`, name, os.Getpid(), localHostEndpointSequence.Add(1))
	}
	directory, err := os.MkdirTemp("", "oa-report-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(directory) })
	return filepath.Join(directory, name+".sock")
}

func localHostReportMachine(t *testing.T, ctx context.Context, provider string) *client.Machine {
	t.Helper()
	principal, err := identity.Self()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reference := wire.ServiceReference{
		Provider: "openabstractions.user-runtime", Capability: "abstraction.facade", Contract: client.ApplicationsV3Contract,
		Scope: wire.ScopeLocal, Transport: "oa-framed-local@1", Endpoint: provider,
	}
	catalog, err := resolution.New([]resolution.Candidate{{Ready: true, Reference: reference}})
	if err != nil {
		t.Fatal(err)
	}
	resolver := localHostReportEndpoint(t, "resolver")
	host, err := resolution.Listen(resolver, catalog, func(*identity.Peer, wire.ServiceReference) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- host.Serve(ctx) }()
	t.Cleanup(func() { host.Close(); <-done })
	return client.NewVerified(resolver, listen.ServerExpectation{Principal: principal, Program: identity.CanonicalProgramPath(program)})
}

func TestLocalHostOpenRetriesMissingNativeEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	machine := localHostReportMachine(t, ctx, localHostReportEndpoint(t, "local-host-missing"))
	retry, err := reportLocalHostSession(ctx, machine, applications.LocalHostDeclaration{}, time.Minute)
	if !retry || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the resolver's absent native endpoint should retry at session open: %v (retry %v)", err, retry)
	}
	for _, unavailable := range []error{err, syscall.ECONNREFUSED} {
		if !localHostConnectionInterrupted(unavailable, true) || localHostConnectionInterrupted(unavailable, false) {
			t.Fatalf("native absence should retry only at session open: %v", unavailable)
		}
	}
	for _, proof := range []error{listen.ErrServerUntrusted, listen.ErrCallerProofUnmet} {
		if localHostConnectionInterrupted(errors.Join(err, proof), true) {
			t.Fatalf("the reporting client retried an explicit proof failure: %v", proof)
		}
	}
	if localHostConnectionInterrupted(fs.ErrPermission, true) {
		t.Fatal("an inaccessible endpoint was treated as absent")
	}
}

type localHostReportAttempt struct {
	declaration applications.LocalHostDeclaration
	connection  <-chan struct{}
	reply       chan applications.DeclareLocalHostResult
}

type localHostReportHandler struct {
	applications.Applications
	call     *listen.FramedCall
	attempts chan<- localHostReportAttempt
}

func (h localHostReportHandler) DeclareLocalHost(declaration applications.LocalHostDeclaration) (applications.DeclareLocalHostResult, error) {
	attempt := localHostReportAttempt{declaration, h.call.SessionDone(), make(chan applications.DeclareLocalHostResult, 1)}
	ctx := h.call.WaitContext()
	select {
	case h.attempts <- attempt:
	case <-ctx.Done():
		return applications.DeclareLocalHostResult{}, ctx.Err()
	}
	select {
	case result := <-attempt.reply:
		return result, nil
	case <-ctx.Done():
		return applications.DeclareLocalHostResult{}, ctx.Err()
	}
}

func TestHoldLocalHostRecoversAfterKeepAndEnable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	provider := localHostReportEndpoint(t, "local-host-report")
	inner, err := listen.ListenFramed(provider, listen.Program)
	if err != nil {
		t.Fatal(err)
	}
	listener := listen.Sessions(inner, listen.SessionOptions{})
	attempts := make(chan localHostReportAttempt)
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			call, err := listen.ReceiveFramed(ctx, conn, listen.Program, 0)
			if err != nil {
				conn.Close()
				return
			}
			dispatch := applications.ApplicationsDispatcher{Handler: localHostReportHandler{call: call, attempts: attempts}}
			reply, err := dispatch.ExchangeFrame(call.Frame)
			if err == nil {
				call.Reply(reply)
			}
			call.Close()
		}
	}()
	t.Cleanup(func() { listener.Close(); <-served })
	machine := localHostReportMachine(t, ctx, provider)
	job := int64(9)
	declaration := applications.LocalHostDeclaration{Base: "http://127.0.0.1:8188", Profiles: []string{"image"}, Job: &job}
	finished := make(chan error, 1)
	go func() { finished <- reportLocalHost(ctx, machine, declaration, 30*time.Millisecond) }()
	respond := func(outcome applications.Outcome, reason string) <-chan struct{} {
		t.Helper()
		select {
		case attempt := <-attempts:
			got := attempt.declaration
			if got.Base != declaration.Base || !slices.Equal(got.Profiles, declaration.Profiles) || got.Job == nil || *got.Job != job || attempt.connection == nil {
				t.Fatalf("report changed the backend or lost its connection: %+v", got)
			}
			attempt.reply <- applications.DeclareLocalHostResult{Outcome: outcome, Reason: reason}
			return attempt.connection
		case err := <-finished:
			t.Fatalf("reporting ended before %s: %v", outcome.String(), err)
		case <-ctx.Done():
			t.Fatalf("reporting did not reach %s: %v", outcome.String(), ctx.Err())
		}
		return nil
	}
	closed := func(connection <-chan struct{}) {
		t.Helper()
		select {
		case <-connection:
		case <-ctx.Done():
			t.Fatal("the old reporting connection remained active")
		}
	}
	closed(respond(applications.OutcomeUnavailable, "host"))
	closed(respond(applications.OutcomeForbidden, "registration:kept"))
	kept := respond(applications.OutcomeApplied, "")
	if disabled := respond(applications.OutcomeForbidden, "registration:kept"); disabled != kept {
		t.Fatal("renewal lost the kept report's physical connection")
	}
	closed(kept)
	closed(respond(applications.OutcomeForbidden, "registration:kept"))
	enabled := respond(applications.OutcomeApplied, "")
	if enabled == kept {
		t.Fatal("re-enabling reused the retired report")
	}
	if denied := respond(applications.OutcomeForbidden, "caller"); denied != enabled {
		t.Fatal("renewal did not use the re-enabled report's connection")
	}
	closed(enabled)
	select {
	case err := <-finished:
		if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the explicit caller refusal was lost: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the explicit caller refusal did not stop reporting")
	}
	backendCtx, stopBackend := context.WithCancel(ctx)
	defer stopBackend()
	go func() { finished <- reportLocalHost(backendCtx, machine, declaration, localHostReportInterval) }()
	closed(respond(applications.OutcomeForbidden, "registration:kept"))
	stopBackend()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopping the backend did not cancel the pending retry: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the pending retry outlasted its backend")
	}
}
