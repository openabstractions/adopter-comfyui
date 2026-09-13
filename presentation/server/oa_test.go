package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-facade/go-core/bootstrap"
	facade "github.com/openabstractions/abstraction-facade/go/abstraction/facade"
	facadeclient "github.com/openabstractions/abstraction-facade/go/client"
	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	logging "github.com/openabstractions/abstraction-logging/go/abstraction/logging"
	rightswire "github.com/openabstractions/abstraction-rights/go/abstraction/rights/api"
	rights "github.com/openabstractions/abstraction-rights/go/client"
)

type fakeApplications struct {
	page       facade.ApplicationPage
	activation facade.ApplicationActivationResult
	observed   int
	activated  int
}

func (f *fakeApplications) Observe(context.Context, string, int64) (facade.ApplicationPage, error) {
	f.observed++
	return f.page, nil
}
func (f *fakeApplications) Activate(context.Context, string) (facade.ApplicationActivationResult, error) {
	f.activated++
	return f.activation, nil
}

type fakeRights struct {
	outcome rightswire.DecisionOutcome
	calls   []string
}

func (f *fakeRights) DecideContext(_ context.Context, action, resource string) (rights.Decision, error) {
	f.calls = append(f.calls, action+" "+resource)
	return rights.Decision{Outcome: f.outcome, PolicyRevision: "policy-1"}, nil
}

type fakeLog struct {
	records []map[string]string
	err     error
}

func (f *fakeLog) Write(_ context.Context, record logging.Record) error {
	attrs := record.Attrs
	copy := map[string]string{}
	for k, v := range attrs {
		copy[k] = v
	}
	f.records = append(f.records, copy)
	return f.err
}

func oaFixture(t *testing.T) (*oaAdapter, *fakeApplications, *fakeRights, *fakeLog, *[]string) {
	t.Helper()
	kinds := []string{}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in command
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		kinds = append(kinds, in.Kind)
		switch in.Kind {
		case "context":
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"application_instance": "oa-instance", "instance": "browser-page", "context": "workflow", "revision": "9", "title": "portrait-workflow.json"}})
		case "preview":
			arguments := in.Arguments.(map[string]any)
			if arguments["application_instance"] != "oa-instance" || arguments["instance"] != "browser-page" || arguments["context"] != "workflow" || arguments["revision"] != "9" || arguments["request_summary"] != "Increase sampling detail for the portrait" {
				t.Errorf("OA preview bridge arguments = %#v", arguments)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"outcome": "proposed", "token": "proposal", "instance": "browser-page", "context": "workflow", "revision": "9", "request_summary": arguments["request_summary"]}})
		case "read":
			arguments := in.Arguments.(map[string]any)
			if arguments["application_instance"] != "oa-instance" || arguments["instance"] != "browser-page" || arguments["context"] != "workflow" || arguments["revision"] != "9" || arguments["operation"] != "op-1" {
				t.Errorf("OA read bridge arguments = %#v", arguments)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"outcome": "applied", "operation": "op-1", "instance": "browser-page", "context": "workflow", "revision": "9", "actual": 24, "request_summary": "Increase sampling detail for the portrait"}})
		}
	}))
	t.Cleanup(h.Close)
	apps := &fakeApplications{page: facade.ApplicationPage{Outcome: facade.ApplicationOutcomePage, Applications: []facade.ApplicationEntry{{
		Descriptor: facade.ApplicationDescriptor{Name: comfyApplication},
		Instances:  []facade.ApplicationInstance{{Instance: "oa-instance", Interfaces: []facade.ApplicationInterface{presentationInterface}, Contexts: []facade.ApplicationContext{{Name: "workflow", Revision: "9"}}}},
	}}}, activation: facade.ApplicationActivationResult{Outcome: facade.ApplicationActivationOutcomeReady, Instance: "oa-instance"}}
	decisions := &fakeRights{outcome: rightswire.DecisionOutcomePermitted}
	logs := &fakeLog{}
	return newOAAdapter(&bridgeClient{endpoint: h.URL, token: "fixture", client: h.Client()}, apps, decisions, logs), apps, decisions, logs, &kinds
}

func validOAPreview() oaPreviewInput {
	return oaPreviewInput{ApplicationInstance: "oa-instance", Instance: "browser-page", Context: "workflow", Revision: "9", NodeID: 1, Widget: "steps", Value: 24, RequestSummary: "Increase sampling detail for the portrait"}
}

func validOARead() oaReadInput {
	return oaReadInput{ApplicationInstance: "oa-instance", Instance: "browser-page", Context: "workflow", Revision: "9", Operation: "op-1"}
}

func TestOADenialHasNoBridgeOrDirectoryEffect(t *testing.T) {
	a, apps, decisions, logs, kinds := oaFixture(t)
	decisions.outcome = rightswire.DecisionOutcomeNotGranted
	result := a.preview(context.Background(), validOAPreview())
	if result["outcome"] != "forbidden" || len(*kinds) != 0 || apps.observed != 0 {
		t.Fatalf("denial result=%v bridge=%v observed=%d", result, *kinds, apps.observed)
	}
	if len(logs.records) != 1 || logs.records[0]["oa.outcome"] != "not_granted" {
		t.Fatalf("denial audit = %#v", logs.records)
	}
}

func TestOARequestSummaryBoundRefusesBeforeReadingWorkflow(t *testing.T) {
	a, apps, _, _, kinds := oaFixture(t)
	input := validOAPreview()
	input.RequestSummary = strings.Repeat("x", 513)
	result := a.preview(context.Background(), input)
	if result["outcome"] != "invalid" || result["reason"] != "request_summary_exceeds_512_bytes" || len(*kinds) != 0 || apps.observed != 0 {
		t.Fatalf("oversized request summary result=%v bridge=%v observed=%d", result, *kinds, apps.observed)
	}
}

func TestOARightsUnavailableRemainsTypedAndHasNoEffect(t *testing.T) {
	a, apps, decisions, _, kinds := oaFixture(t)
	decisions.outcome = rightswire.DecisionOutcomeUnavailable
	result := a.preview(context.Background(), validOAPreview())
	if result["outcome"] != "unavailable" || result["reason"] != "unavailable" || len(*kinds) != 0 || apps.observed != 0 {
		t.Fatalf("unavailable result=%v bridge=%v observed=%d", result, *kinds, apps.observed)
	}
}

func TestOAPreviewRequiresBridgeAndDirectoryBindingThenAudits(t *testing.T) {
	a, apps, _, logs, kinds := oaFixture(t)
	result := a.preview(context.Background(), validOAPreview())
	if result["outcome"] != "proposed" || len(*kinds) != 2 || (*kinds)[0] != "context" || (*kinds)[1] != "preview" || apps.observed != 1 {
		t.Fatalf("preview result=%v bridge=%v observed=%d", result, *kinds, apps.observed)
	}
	if _, exposed := result["token"]; exposed {
		t.Fatalf("proposal effect handle exposed to MCP: %v", result)
	}
	if result["application_instance"] != "oa-instance" || result["workflow_title"] != "portrait-workflow.json" || result["request_summary"] != "Increase sampling detail for the portrait" {
		t.Fatalf("verified OA application binding omitted: %v", result)
	}
	if len(logs.records) != 1 || logs.records[0]["oa.application_instance"] != "oa-instance" || logs.records[0]["oa.context"] != "workflow" || logs.records[0]["oa.revision"] != "9" {
		t.Fatalf("preview audit = %#v", logs.records)
	}
	read := a.readOutcome(context.Background(), validOARead())
	if read["outcome"] != "applied" || read["request_summary"] != "Increase sampling detail for the portrait" || read["workflow_title"] != "portrait-workflow.json" || len(*kinds) != 4 || (*kinds)[2] != "context" || (*kinds)[3] != "read" {
		t.Fatalf("read result=%v bridge=%v", read, *kinds)
	}
}

func TestOAStaleAndUnauditedPreviewNeverReachEffect(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*oaAdapter, *fakeApplications, *fakeLog, *oaPreviewInput)
		want string
	}{
		{"caller binding", func(_ *oaAdapter, _ *fakeApplications, _ *fakeLog, in *oaPreviewInput) { in.Revision = "8" }, "stale"},
		{"directory binding", func(_ *oaAdapter, apps *fakeApplications, _ *fakeLog, _ *oaPreviewInput) {
			apps.page.Applications[0].Instances[0].Contexts[0].Revision = "8"
		}, "stale"},
		{"audit", func(_ *oaAdapter, _ *fakeApplications, logs *fakeLog, _ *oaPreviewInput) {
			logs.err = errors.New("sink unavailable")
		}, "unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, apps, _, logs, kinds := oaFixture(t)
			input := validOAPreview()
			test.edit(a, apps, logs, &input)
			result := a.preview(context.Background(), input)
			if result["outcome"] != test.want || len(*kinds) != 1 || (*kinds)[0] != "context" {
				t.Fatalf("result=%v bridge=%v", result, *kinds)
			}
		})
	}
}

func TestOAReadRequiresCurrentExactBinding(t *testing.T) {
	a, _, _, _, kinds := oaFixture(t)
	input := validOARead()
	input.Context = "old-workflow"
	if result := a.readOutcome(context.Background(), input); result["outcome"] != "stale" || len(*kinds) != 1 || (*kinds)[0] != "context" {
		t.Fatalf("stale read result=%v bridge=%v", result, *kinds)
	}
}

func TestOAReadRefusesMismatchedReturnedBinding(t *testing.T) {
	a, _, _, _, _ := oaFixture(t)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in command
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		result := map[string]any{"application_instance": "oa-instance", "instance": "browser-page", "context": "workflow", "revision": "9"}
		if in.Kind == "read" {
			result = map[string]any{"outcome": "applied", "instance": "other-page", "context": "workflow", "revision": "9"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
	}))
	defer h.Close()
	a.bridge = &bridgeClient{endpoint: h.URL, token: "fixture", client: h.Client()}
	if result := a.readOutcome(context.Background(), validOARead()); result["outcome"] != "stale" || result["reason"] != "result_binding_changed" {
		t.Fatalf("mismatched result binding = %v", result)
	}
}

func TestOAActivationIsSeparate(t *testing.T) {
	a, apps, _, _, kinds := oaFixture(t)
	result := a.activate(context.Background())
	if result["outcome"] != facade.ApplicationActivationOutcomeReady.String() || apps.activated != 1 || len(*kinds) != 0 {
		t.Fatalf("activation result=%v activated=%d bridge=%v", result, apps.activated, *kinds)
	}
}

func TestOAActivationRequiresAuditBeforeDirectoryCall(t *testing.T) {
	a, apps, _, logs, kinds := oaFixture(t)
	logs.err = errors.New("sink unavailable")
	result := a.activate(context.Background())
	if result["outcome"] != "unavailable" || apps.activated != 0 || len(*kinds) != 0 {
		t.Fatalf("activation result=%v activated=%d bridge=%v", result, apps.activated, *kinds)
	}
}

func TestOAMachineRequiresPairedTrustedRuntimeFlags(t *testing.T) {
	oldSelect, oldVerified := selectOADevelopment, newOAVerifiedMachine
	t.Cleanup(func() { selectOADevelopment, newOAVerifiedMachine = oldSelect, oldVerified })
	program := filepath.Join(t.TempDir(), "runtime.exe")
	selected := bootstrap.Selection{Endpoint: "selected-endpoint", Server: listen.ServerExpectation{Principal: identity.User{Kind: "posix", UID: 7, GID: 8}, Program: program}}
	var selectErr error
	var selectedArgs []string
	verified := 0
	selectOADevelopment = func(endpoint, program string) (bootstrap.Selection, error) {
		selectedArgs = append(selectedArgs, endpoint, program)
		return selected, selectErr
	}
	newOAVerifiedMachine = func(endpoint string, server listen.ServerExpectation) *facadeclient.Machine {
		verified++
		if endpoint != selected.Endpoint || !reflect.DeepEqual(server, selected.Server) {
			t.Fatalf("selected trust changed: %q %+v", endpoint, server)
		}
		return oldVerified(endpoint, server)
	}
	if machine, err := oaMachine("", ""); err != nil || machine == nil || len(selectedArgs) != 0 || verified != 0 {
		t.Fatalf("installed discovery selected development: %v %v", machine, err)
	}
	if _, err := oaMachine("endpoint", ""); err == nil {
		t.Fatal("endpoint without runtime program accepted")
	}
	if _, err := oaMachine("", program); err == nil || len(selectedArgs) != 0 || verified != 0 {
		t.Fatal("paired explicit flags bypassed")
	}
	selectErr = bootstrap.ErrDevelopmentProgram
	if _, err := oaMachine("endpoint", "relative.exe"); !errors.Is(err, selectErr) || verified != 0 {
		t.Fatal("relative runtime program accepted")
	}
	selectErr = errors.New("current account unavailable")
	if _, err := oaMachine("endpoint", program); !errors.Is(err, selectErr) || verified != 0 {
		t.Fatal("account lookup failure did not stop verified construction")
	}
	selectErr = nil
	t.Setenv(bootstrap.RuntimeEndpointVariable, "from-environment")
	if machine, err := oaMachine("endpoint", program); err != nil || machine == nil || verified != 1 {
		t.Fatal(machine, err)
	}
	if !reflect.DeepEqual(selectedArgs[len(selectedArgs)-2:], []string{"endpoint", program}) {
		t.Fatalf("explicit selection arguments changed: %v", selectedArgs)
	}
}
