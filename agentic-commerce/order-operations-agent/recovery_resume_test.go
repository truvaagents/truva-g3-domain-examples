package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/truvaagents/truva-g3/core"
	o "github.com/truvaagents/truva-g3/orchestration"
)

// The first phase retrieves policy. The agent's real planning hook supplies
// the recovery, verification and notification steps in the second phase.
type recoveryPlanner struct {
	calls       atomic.Int32
	retryPolicy bool
}

func (p *recoveryPlanner) GenerateResponse(ctx context.Context, prompt string, opts *core.AIOptions) (*core.AIResponse, error) {
	switch p.calls.Add(1) {
	case 1:
		return &core.AIResponse{Content: `{"terminal":false,"continuation_note":"Check policy before proceeding","steps":[{"step_id":"step-1","agent_name":"commerce-core","instruction":"Evaluate policy","metadata":{"capability":"evaluate_recovery_policy","parameters":{"order_id":"ord"}}}]}`}, nil
	case 2:
		if p.retryPolicy {
			return &core.AIResponse{Content: `{"terminal":false,"continuation_note":"Check the corrected evaluation","steps":[{"step_id":"step-2","agent_name":"commerce-core","instruction":"Reevaluate with distinct evidence","metadata":{"capability":"evaluate_recovery_policy","parameters":{"order_id":"ord","option_id":"replace"}}}]}`}, nil
		}
		fallthrough
	case 3:
		return &core.AIResponse{Content: `{"terminal":true,"steps":[]}`}, nil
	default:
		return auditAI{}.GenerateResponse(ctx, prompt, opts)
	}
}

type projectionOutage struct {
	core.TaskStore
	failures   int
	disconnect context.CancelFunc
}

func (s *projectionOutage) Update(ctx context.Context, task *core.Task) error {
	if s.disconnect != nil {
		s.disconnect()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if s.failures > 0 {
		s.failures--
		return fmt.Errorf("task store unavailable")
	}
	return s.TaskStore.Update(ctx, task)
}

func TestApprovedResume(t *testing.T) {
	for _, scenario := range []string{"success", "transient_update", "disconnect_after_execution", "repair_on_replay", "missing_receipt", "stale", "policy_changed", "notification_failed", "pending", "policy_retry", "policy_retry_notify_failed"} {
		t.Run(scenario, func(t *testing.T) { testRecoveryResume(t, scenario) })
	}
}

func testRecoveryResume(t *testing.T, scenario string) {
	t.Setenv("TRUVAG3_AGENT_NAME", "order-operations-agent")
	ctx := t.Context()
	ms := miniredis.RunT(t)
	cpStore, e := o.NewRedisCheckpointStore(o.WithCheckpointRedisURL("redis://" + ms.Addr()))
	if e != nil {
		t.Fatal(e)
	}
	defer func() { _ = cpStore.Close() }()
	var executed, verified, notified, evaluated atomic.Int32
	retryPolicy := scenario == "policy_retry" || scenario == "policy_retry_notify_failed"
	failNotification := scenario == "notification_failed" || scenario == "policy_retry_notify_failed"
	var approval atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/policy":
			if evaluated.Add(1) == 1 && retryPolicy {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"success":false,"error":{"code":"INVALID_OPERATION","message":"duplicate evidence section","retryable":false}}`)
				return
			}
			fmt.Fprint(w, `{"success":true,"data":{"order_id":"ord","outcome":"approval_required","option_id":"replace","order_version":1,"decision_token":"approval.test"}}`)
			return
		case "/do":
			executed.Add(1)
			var params map[string]any
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil || params["approval_reference"] != approval.Load() || params["approval_proof"] != approvalProof([]byte("fixture"), approval.Load().(string), "approval.test", "ord:replace:v1") {
				t.Error("missing approved proof")
			}
			if scenario == "policy_changed" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"success":false,"error":{"code":"POLICY_BASIS_CHANGED","message":"POLICY_BASIS_CHANGED","retryable":false}}`)
				return
			}
			if scenario == "stale" {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"success":false,"error":{"code":"ORDER_STATE_CHANGED","message":"ORDER_STATE_CHANGED","retryable":false}}`)
				return
			}
		case "/verify":
			verified.Add(1)
		case "/notify":
			notified.Add(1)
			if failNotification {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"success":false,"error":{"code":"BAD_REQUEST","message":"notification failed","retryable":false}}`)
				return
			}
		}
		fmt.Fprint(w, `{"success":true,"data":{"order_id":"ord","command_id":"cmd","verified":true,"channel":"email","notification_id":"n"}}`)
	}))
	defer server.Close()
	disc := core.NewMockDiscovery()
	caps := []core.Capability{{Name: "evaluate_recovery_policy", Endpoint: "/policy"}, {Name: "execute_recovery_command", Endpoint: "/do"}, {Name: "verify_order_outcome", Endpoint: "/verify"}, {Name: "send_synthetic_notification", Endpoint: "/notify"}}
	if e = disc.Register(ctx, &core.ServiceInfo{ID: "commerce-core", Name: "commerce-core", Address: "127.0.0.1", Port: server.Listener.Addr().(*net.TCPAddr).Port, Type: core.ComponentTypeTool, Capabilities: caps}); e != nil {
		t.Fatal(e)
	}
	task := core.NewTask("task-1", "order_recovery", map[string]any{"order_id": "ord", "signal": "late", "event_id": "event-test"})
	rc := redis.NewClient(&redis.Options{Addr: ms.Addr()})
	defer func() { _ = rc.Close() }()
	sc := o.DefaultRedisTaskStoreConfig()
	sc.Logger = &core.NoOpLogger{}
	ts := o.NewRedisTaskStore(rc, &sc)
	cfg := o.NewDefaultOrchestratorConfig()
	cfg.CacheEnabled = false
	cfg.HITL.Enabled = true
	cfg.HITL.DefaultTimeout = time.Hour
	cfg.HITL.RequirePlanApproval = false
	logger := &core.NoOpLogger{}
	planner := &recoveryPlanner{retryPolicy: retryPolicy}
	states := newGovernedPlanStateStore()
	orch, e := o.CreateResolvedOrchestrator(cfg, o.OrchestratorDependencies{Discovery: disc, AIClient: planner, Logger: logger,
		PipelineHooks: []core.PipelineHook{&governedOrderPlanHook{states: states}, &governedOrderResponseHook{}},
	})
	if e != nil {
		t.Fatal(e)
	}
	defer orch.Stop()
	controller := o.NewInterruptController(newDecisionAwarePolicy(cfg.HITL, logger), cpStore, o.NewNoOpInterruptHandler())
	orch.SetInterruptController(controller)
	if e = orch.Start(ctx); e != nil {
		t.Fatal(e)
	}
	base := core.NewBaseAgent("order-operations-agent")
	base.Logger = logger
	base.Discovery = disc
	base.AI = planner
	a := &OrderOperationsAgent{BaseAgent: base, controlKey: []byte("fixture"), orchestrator: orch, taskStore: ts, receipts: recoveryReceipts{client: rc, ttl: sc.TTL}, planStates: states, hitl: &HITLInfrastructure{CheckpointStore: cpStore}}
	a.hitl.Resumer, e = a.newRecoveryResumer(cpStore)
	if e != nil {
		t.Fatal(e)
	}
	if err := a.HandleOrderRecovery(ctx, task, &auditProgress{}); err != nil {
		t.Fatal(err)
	}
	row, _ := task.Result.(map[string]any)
	id, _ := row["checkpoint_id"].(string)
	if id == "" || row["status"] != "pending_approval" || executed.Load() != 0 {
		t.Fatalf("expected pending task: %+v", row)
	}
	approval.Store(id)
	task.Status = core.TaskStatusCompleted
	if err := ts.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	if scenario != "pending" {
		if _, err := controller.ProcessCommand(ctx, &o.Command{Type: o.CommandApprove, CheckpointID: id}); err != nil {
			t.Fatal(err)
		}
	}
	outage := &projectionOutage{TaskStore: ts}
	a.taskStore = outage
	first := http.StatusOK
	wantStatus := o.CheckpointStatusCompleted
	wantResult := "completed"
	wantTask := core.TaskStatusCompleted
	commands, followups := int32(1), int32(1)
	switch scenario {
	case "transient_update":
		outage.failures = 1
	case "repair_on_replay", "missing_receipt":
		outage.failures = 2
		first = http.StatusInternalServerError
	case "stale", "policy_changed":
		first, wantStatus, wantResult, wantTask, followups = http.StatusConflict, o.CheckpointStatusApproved, "replan_required", core.TaskStatusFailed, 0
	case "policy_retry":
		first, wantStatus = http.StatusConflict, o.CheckpointStatusApproved
	case "notification_failed", "policy_retry_notify_failed":
		first, wantStatus = http.StatusInternalServerError, o.CheckpointStatusApproved
	case "pending":
		first, wantStatus, wantResult, commands, followups = http.StatusConflict, o.CheckpointStatusPending, "pending_approval", 0, 0
	}
	for attempt, want := range []int{first, http.StatusConflict} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hitl/resume/"+id, nil)
		if scenario == "disconnect_after_execution" && attempt == 0 {
			var requestCtx context.Context
			requestCtx, outage.disconnect = context.WithCancel(req.Context())
			defer outage.disconnect()
			req = req.WithContext(requestCtx)
		}
		a.HandleHITLResume(w, req)
		after, e := cpStore.LoadCheckpoint(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		current, te := ts.Get(ctx, task.ID)
		if te != nil {
			t.Fatal(te)
		}
		tm, _ := current.Result.(map[string]any)
		if scenario == "repair_on_replay" || scenario == "missing_receipt" {
			if attempt == 0 || scenario == "missing_receipt" {
				if w.Code != http.StatusInternalServerError || after.Status != o.CheckpointStatusCompleted || tm["status"] != "pending_approval" || executed.Load() != 1 || verified.Load() != 1 || notified.Load() != 1 {
					t.Fatalf("unconfirmed projection HTTP=%d cp=%s task=%v commands=%d", w.Code, after.Status, tm, executed.Load())
				}
				if scenario == "missing_receipt" {
					ms.Del(a.receipts.key(after))
				}
				// The second POST must use durable state, with no in-memory attempt.
				a.taskStore = ts
				continue
			}
			if tm["request_id"] == nil || tm["approved_checkpoint_id"] != id {
				t.Fatalf("missing saved result: %v", tm)
			}
		}
		if w.Code != want || current.Status != wantTask || tm["status"] != wantResult || after.Status != wantStatus || after.ResolvedParameters["approval_proof"] != nil {
			t.Fatalf("HTTP=%d want=%d body=%s checkpoint=%s task=%v", w.Code, want, w.Body.String(), after.Status, tm)
		}
		if wantResult == "replan_required" {
			expected := terminalOutcomeStateChanged
			if scenario == "policy_changed" {
				expected = terminalOutcomePolicyChanged
			}
			if tm["terminal_outcome"] != expected || tm["retry_same_event"] != true {
				t.Fatalf("bad replan result: %v", tm)
			}
		}
		if wantResult == "completed" {
			audit, _ := tm["audit"].(map[string]any)
			if tm["terminal_outcome"] != "recovered" || tm["execution_success"] != (wantStatus == o.CheckpointStatusCompleted) || (audit["notification_status"] == "failed") != failNotification {
				t.Fatalf("bad recovery audit: %v", tm)
			}
		}
		if scenario == "policy_retry" && attempt == 0 {
			var delivery struct {
				Terminal         string `json:"terminal_outcome"`
				Retryable        *bool  `json:"retryable"`
				ExecutionSuccess *bool  `json:"execution_success"`
			}
			if json.Unmarshal(w.Body.Bytes(), &delivery) != nil || delivery.Terminal != "recovered" || delivery.Retryable == nil || *delivery.Retryable || delivery.ExecutionSuccess == nil || *delivery.ExecutionSuccess {
				t.Fatalf("missing verified non-retryable result: %s", w.Body.String())
			}
		}
		wantEvaluations := int32(1)
		if retryPolicy {
			wantEvaluations = 2
		}
		if evaluated.Load() != wantEvaluations || executed.Load() != commands || verified.Load() != followups || notified.Load() != followups {
			t.Fatalf("dispatches=%d/%d/%d", executed.Load(), verified.Load(), notified.Load())
		}
	}
}
