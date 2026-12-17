package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/truvaagents/truva-g3/core"
	o "github.com/truvaagents/truva-g3/orchestration"
)

type fixtureTaskStore struct {
	core.TaskStore
	task *core.Task
}

func (s fixtureTaskStore) Get(context.Context, string) (*core.Task, error) { return s.task, nil }

type auditAI struct{}

func (auditAI) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	return &core.AIResponse{Content: `{"status":"benign","summary":"Fixture decision","findings":[]}`, FinishReason: "stop"}, nil
}

type auditProgress struct{ final string }

func (p *auditProgress) Report(e *core.TaskProgress) error {
	if e.Percentage == 100 {
		p.final = e.StepName
		return fmt.Errorf("progress store unavailable")
	}
	return nil
}
func TestFailedEvidenceDoesNotPersistBenign(t *testing.T) {

	var errCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		errCalls.Add(1)
		w.WriteHeader(400)
		fmt.Fprint(w, `{"success":false,"error":{"code":"MISSING_FIELD","message":"missing","retryable":false}}`)
	}))
	defer server.Close()
	disc := core.NewMockDiscovery()
	err := disc.Register(t.Context(), &core.ServiceInfo{ID: "fixture", Name: "maintenance-evidence-tool", Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeTool, Capabilities: []core.Capability{{Name: "get_service_evidence", Endpoint: "/a"}}})
	if err != nil {
		t.Fatal(err)
	}
	plan := &o.RoutingPlan{PlanID: "testplan", OriginalRequest: "fixture", Mode: o.ModeAutonomous, PhaseNumber: 1}
	cap := "get_service_evidence"

	plan.Steps = append(plan.Steps, o.RoutingStep{StepID: "step-1", AgentName: "maintenance-evidence-tool", Instruction: "read a fixture", Metadata: map[string]any{"capability": cap, "parameters": map[string]any{"profile_id": "service", "observation_id": "observation-1"}}})
	logger := &core.NoOpLogger{}
	config := o.NewDefaultOrchestratorConfig()
	config.CacheEnabled = false
	orch, err := o.CreateResolvedOrchestrator(config, o.OrchestratorDependencies{Discovery: disc, AIClient: auditAI{}, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	defer orch.Stop()
	if err := orch.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx := o.WithPlanOverride(t.Context(), plan)
	base := core.NewBaseAgent("fixture-agent")
	base.Logger = logger
	base.AI = auditAI{}
	base.Discovery = disc
	agent := budgetAgent(t)
	agent.BaseAgent = base
	agent.orchestrator = orch
	agent.profile.InvestigationReady = true
	agent.profile.Limits.MaximumFindings = 10
	agent.profile.Limits.MaximumObservationRefs = 4
	agent.profile.Limits.MaximumObjectiveBytes = 500
	task := core.NewTask("case-probe", investigationTaskType, map[string]any{"profile_id": "coordinator", "case_id": "audit-1", "objective": "Assess the observation against the approved contract.", "observation_refs": []string{"observation-1"}})
	agent.taskStore = fixtureTaskStore{task: task}
	progress := &auditProgress{}
	err = agent.handleInvestigationTask(ctx, task, progress)
	if progress.final != "case_recorded" {
		t.Fatalf("last progress %q", progress.final)
	}
	got, readErr := agent.cases.get(ctx, "audit-1")
	if err != nil || readErr != nil || got.Result == nil {
		t.Fatalf("err=%v readErr=%v persisted status=%v", err, readErr, got.Status)
	}
	progress.final = ""
	if err := agent.handleInvestigationTask(ctx, task, progress); err != nil {
		t.Fatalf("duplicate delivery: %v", err)
	}
	if progress.final != "case_recorded" {
		t.Fatalf("duplicate delivery progress %q", progress.final)
	}
	if errCalls.Load() != 1 || got.Disposition != "inconclusive" || got.Result.ModelDecision.Status != "benign" || got.Result.ExecutionSuccess || len(got.Result.FailedOperations) != 1 {
		t.Fatalf("unexpected result: %+v", got.Result)
	}
}

func TestBenignRequiresScopedEvidence(t *testing.T) {
	a := budgetAgent(t)
	a.profile.ServiceProfileID = "service"
	a.profile.RepositoryID = "repo"
	a.profile.ExpectedServiceProfileVersion = "v1"
	receipt := func(capability, fields string) o.StepResult {
		return o.StepResult{AgentName: "maintenance-evidence-tool", Capability: capability, Success: true, Response: `{"success":true,"data":{"profile_id":"service","profile_version":"v1",` + fields + `}}`}
	}
	profile := receipt("get_service_profile", `"assessment_ready":true,"contract_references":[{"kind":"git","revision":"r1","path":"contract"}]`)
	read := o.StepResult{AgentName: "maintenance-source-tool", Capability: "read_source_file", Success: true, Response: `{"success":true,"data":{"repository_id":"repo","revision_sha":"r1","path":"contract","content":"Invalid requests return 400."}}`}
	changed := func(from, to string) o.StepResult {
		step := read
		step.Response = strings.Replace(step.Response, from, to, 1)
		return step
	}
	failed := read
	failed.Success = false
	obs := receipt("get_service_evidence", `"observation":{"observation_id":"one","operation":"checkout","http_status":200,"serving_revision":"rev","order_id":"a"},"outcome_reference":{"outcome_id":"a"}`)
	rejected := receipt("get_service_evidence", `"observation":{"observation_id":"two","operation":"checkout","http_status":400,"serving_revision":"rev"}`)
	ledger := receipt("get_business_outcome", `"outcome_id":"a","request":{"order_id":"a"},"ledger":{"writes":1}`)
	other := receipt("get_business_outcome", `"outcome_id":"b","request":{"order_id":"b"},"ledger":{"writes":1}`)
	skipped := ledger
	skipped.Skipped = true
	stale := profile
	stale.Response = strings.ReplaceAll(stale.Response, "v1", "v0")
	for _, tc := range []struct {
		name  string
		steps []o.StepResult
		want  bool
	}{
		{"full despite failed lookup", []o.StepResult{{}, read, profile, obs, rejected, ledger}, true},
		{"missing contract", []o.StepResult{profile, obs, rejected, ledger}, false},
		{"failed read", []o.StepResult{profile, obs, rejected, ledger, failed}, false},
		{"wrong revision", []o.StepResult{profile, obs, rejected, ledger, changed("r1", "r2")}, false},
		{"wrong repository", []o.StepResult{profile, obs, rejected, ledger, changed(`"repo"`, `"another"`)}, false},
		{"wrong path", []o.StepResult{profile, obs, rejected, ledger, changed("contract", "other")}, false},
		{"empty content", []o.StepResult{profile, obs, rejected, ledger, changed("Invalid requests return 400.", " ")}, false},
		{"recovered read", []o.StepResult{profile, obs, rejected, ledger, failed, read}, true},
		{"missing observation", []o.StepResult{read, profile, obs, ledger}, false},
		{"other ledger", []o.StepResult{read, profile, obs, rejected, other}, false},
		{"skipped", []o.StepResult{read, profile, obs, rejected, skipped}, false},
		{"wrong profile version", []o.StepResult{read, stale, obs, rejected, ledger}, false},
	} {
		if a.hasBenignEvidence([]string{"one", "two"}, tc.steps) != tc.want {
			t.Error(tc.name)
		}
	}
}
