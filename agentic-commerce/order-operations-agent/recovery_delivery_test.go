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

type auditAI struct{}

func (auditAI) GenerateResponse(context.Context, string, *core.AIOptions) (*core.AIResponse, error) {
	return &core.AIResponse{Content: "Fixture response."}, nil
}

type auditProgress struct{ final string }

func (p *auditProgress) Report(e *core.TaskProgress) error {
	if e.Percentage == 100 {
		p.final = e.Message
	}
	return nil
}
func TestPolicyDelivery(t *testing.T) {
	for _, kind := range []string{"failed", "allowed", "denied"} {
		t.Run(kind, func(t *testing.T) {

			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")

				calls.Add(1)
				if kind != "failed" {
					fmt.Fprintf(w, `{"success":true,"data":{"outcome":%q,"order_id":"order-fixture"}}`, kind)
					return
				}
				w.WriteHeader(400)
				fmt.Fprint(w, `{"success":false,"error":{"code":"MISSING_FIELD","message":"missing","retryable":false}}`)
			}))
			defer server.Close()
			disc := core.NewMockDiscovery()
			err := disc.Register(t.Context(), &core.ServiceInfo{ID: "fixture", Name: "commerce-core", Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeTool, Capabilities: []core.Capability{{Name: "evaluate_recovery_policy", Endpoint: "/a"}}})
			if err != nil {
				t.Fatal(err)
			}
			plan := &o.RoutingPlan{PlanID: "testplan", OriginalRequest: "fixture", Mode: o.ModeAutonomous, PhaseNumber: 1}
			cap := "evaluate_recovery_policy"

			plan.Steps = append(plan.Steps, o.RoutingStep{StepID: "step-1", AgentName: "commerce-core", Instruction: "read a fixture", Metadata: map[string]any{"capability": cap, "parameters": map[string]any{"order_id": "order-fixture"}}})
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
			a := &OrderOperationsAgent{BaseAgent: base, orchestrator: orch, planStates: newGovernedPlanStateStore()}
			task := core.NewTask("task-id", "recovery", map[string]any{"order_id": "order-fixture", "signal": "late", "event_id": "event-fixture", "decision_time": "2026-12-12T15:00:00Z"})
			p := &auditProgress{}
			err = a.HandleOrderRecovery(ctx, task, p)
			row, _ := task.Result.(map[string]any)
			if calls.Load() != 1 {
				t.Fatal("unexpected repeat policy evaluation")
			}
			if kind == "allowed" {
				if err == nil || p.final != "" || task.Result != nil {
					t.Fatalf("allowed but no command: err=%v progress=%s", err, p.final)
				}
				return
			}
			if kind == "denied" {
				if err != nil || row["status"] != "completed" || row["terminal_outcome"] != "denied" || p.final == "" {
					t.Fatalf("err=%v result=%+v progress=%s", err, row, p.final)
				}
				return
			}
			if err != nil || row["status"] != "incomplete" || row["terminal_outcome"] != "no_mutation" || !strings.Contains(p.final, "unresolved") {
				t.Fatalf("err=%v result=%+v progress=%s", err, row, p.final)
			}
		})
	}
}

func TestNotificationDoesNotChangeVerifiedRecovery(t *testing.T) {
	tracker := &recoveryOutcomeTracker{}
	record := func(capability, data string) {
		tracker.Record(o.RoutingStep{}, o.StepResult{Capability: capability, Success: data != "", Response: `{"success":true,"data":` + data + `}`})
	}
	record("execute_recovery_command", `{"command_id":"cmd","order_id":"order"}`)
	record("verify_order_outcome", `{"verified":true,"command_id":"cmd","order_id":"order"}`)
	for _, tc := range []struct{ payload, status string }{
		{`{"notification_id":"n","channel":"email","order_id":"order","command_id":"different"}`, "unconfirmed"},
		{"", "failed"},
		{`{"notification_id":"n","channel":"email","order_id":"order","command_id":"cmd"}`, "confirmed"},
	} {
		record("send_synthetic_notification", tc.payload)
		terminal, _ := tracker.Result()
		if terminal != terminalOutcomeRecovered || tracker.AuditSummary()["notification_status"] != tc.status {
			t.Fatalf("terminal=%s audit=%v", terminal, tracker.AuditSummary())
		}
	}
}
