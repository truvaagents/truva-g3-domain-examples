package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/truvaagents/truva-g3/core"
	"github.com/truvaagents/truva-g3/orchestration"
	"github.com/truvaagents/truva-g3/telemetry"
)

var errSupersededApproval = errors.New("task is no longer waiting for this approval")

func (a *OrderOperationsAgent) newRecoveryResumer(store orchestration.CheckpointResumePersistence) (*orchestration.ResumeCoordinator, error) {
	config, err := orchestration.LoadResumeCoordinatorRuntimeConfigFromEnvironment(orchestration.DefaultResumeCoordinatorRuntimeConfig(), os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("resume configuration: %w", err)
	}
	if a.receipts.client == nil || a.receipts.ttl <= 0 {
		return nil, errors.New("recovery receipt store is required")
	}
	a.resumeCleanupTimeout = config.CleanupTimeout
	executor := orchestration.ResumeExecutorFunc(func(ctx context.Context, cp *orchestration.ExecutionCheckpoint) (*orchestration.ExecutionResult, error) {
		return (&recoveryResume{agent: a}).ExecuteResume(ctx, cp)
	})
	return orchestration.NewResumeCoordinator(store, executor, config, orchestration.WithResumeLogger(a.Logger))
}

// One adapter per request. Only the coordinator may claim and finalize the
// checkpoint. The handler projects the result onto the original task.
type recoveryResume struct {
	agent      *OrderOperationsAgent
	checkpoint *orchestration.ExecutionCheckpoint
	response   *orchestration.OrchestratorResponse
	tracker    recoveryOutcomeTracker
}

func (r *recoveryResume) ExecuteResume(ctx context.Context, cp *orchestration.ExecutionCheckpoint) (*orchestration.ExecutionResult, error) {
	taskID, _ := cp.UserContext["task_id"].(string)
	store := r.agent.getTaskStore()
	if taskID == "" || store == nil {
		return nil, errors.New("missing approval task or task store")
	}
	task, err := store.Get(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("load approval task: %w", err)
	}
	// Failed executions release their claim. A replan or verified order
	// must never dispatch the old command on a second resume.
	current, _ := task.Result.(map[string]any)
	if current["status"] != "pending_approval" || current["checkpoint_id"] != cp.CheckpointID {
		return nil, errSupersededApproval
	}
	r.checkpoint = cp
	if cp.Plan == nil || cp.CurrentStep == nil {
		return nil, errors.New("missing approved recovery step or plan")
	}
	if err := validateRecoveryCompletionPlan(*cp.CurrentStep, cp.Plan); err != nil {
		return nil, err
	}
	r.tracker.Restore(cp.StepResults)
	_, policy := r.tracker.Result()
	if policy != "approval_required" {
		return nil, errors.New("missing approval-required policy decision")
	}
	params := maps.Clone(cp.ResolvedParameters)
	token, _ := params["decision_token"].(string)
	key, _ := params["idempotency_key"].(string)
	if token == "" || key == "" {
		return nil, errors.New("missing approval decision token or idempotency key")
	}
	params["approval_reference"] = cp.CheckpointID
	params["approval_proof"] = approvalProof(r.agent.controlKey, cp.CheckpointID, token, key)
	ctx = orchestration.WithPreResolvedParams(ctx, params, cp.CurrentStep.StepID)
	ctx = orchestration.WithStepCallback(ctx, func(_ int, _ int, step orchestration.RoutingStep, result orchestration.StepResult) {
		r.tracker.Record(step, result)
	})
	orch := r.agent.getOrchestrator()
	if orch == nil {
		return nil, errors.New("orchestrator unavailable")
	}
	var execution *orchestration.ExecutionResult
	r.response, execution, err = orch.ProcessRequestWithExecution(ctx, cp.OriginalRequest, cp.UserContext)
	if err != nil {
		if !orchestration.IsInterrupted(err) {
			r.tracker.recordResumeGuard(err.Error())
		}
		return execution, err
	}
	if err := incompleteApprovedResumeOutcomeError(r.tracker.Result()); err != nil {
		return execution, err
	}
	if execution != nil && execution.Success {
		// Keep the verified evidence before the coordinator finalizes. A later
		// delivery retry needs both this receipt and a completed checkpoint.
		receiptCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.agent.resumeCleanupTimeout)
		defer cancel()
		if err := r.agent.receipts.save(receiptCtx, cp, r.verifiedResult()); err != nil {
			// A storage failure after a verified mutation is never grounds to release
			// the claim. The handler can still write the task from this live attempt.
			telemetry.RecordSpanError(ctx, errors.New("recovery receipt unavailable"))
			r.agent.Logger.ErrorWithContext(ctx, "Could not retain verified recovery evidence", map[string]any{
				"operation": "recovery_receipt_save", "checkpoint_id": cp.CheckpointID, "task_id": taskID,
				"error_type": "persistence", "error": "recovery receipt unavailable",
			})
		}
	}
	return execution, nil
}

// Only classify an aggregate failure after the coordinator has released its
// claim. Never translate a run, delivery, renewal or persistence error.
func (r *recoveryResume) onlyHistoricalFailures(execution *orchestration.ExecutionResult, failure *orchestration.ErrCheckpointResumeLifecycle) bool {
	if failure == nil || failure.Stage != "execute" || failure.ExecutionError != nil || execution == nil || execution.Success {
		return false
	}
	if _, ok := failure.Cause.(*orchestration.ErrCheckpointExecutionFailed); !ok {
		return false
	}
	found := false
	for _, step := range execution.Steps {
		if !step.Success {
			prior := r.checkpoint.StepResults[step.StepID]
			if prior == nil || prior.Success {
				return false
			}
			found = true
		}
	}
	r.tracker.mu.Lock()
	defer r.tracker.mu.Unlock()
	return found && r.tracker.notificationStatus() == "confirmed"
}

func (r *recoveryResume) verifiedResult() map[string]any {
	id := r.checkpoint.CheckpointID
	terminal, policy := r.tracker.Result()
	result := map[string]any{
		"terminal_outcome": terminal, "policy_outcome": policy,
		"approved_checkpoint_id": id, "resumed_from": id,
		"response": r.tracker.DeterministicResponse(terminal, policy, id),
		"audit":    r.tracker.AuditSummary(),
	}
	if r.response != nil {
		result["tools_used"] = r.response.AgentsInvolved
		result["request_id"] = r.response.RequestID
	}
	return result
}

// Receipts use the existing Commerce Redis connection and expire with the
// task retention window. Never store approval proofs or the checkpoint body.
type recoveryReceipts struct {
	client *redis.Client
	keys   core.RedisKeyspace
	ttl    time.Duration
}

func (s recoveryReceipts) key(cp *orchestration.ExecutionCheckpoint) string {
	return s.keys.Plain("commerce", "recovery", cp.CheckpointID, cp.ResumeState.AttemptID)
}

func (s recoveryReceipts) save(ctx context.Context, cp *orchestration.ExecutionCheckpoint, result map[string]any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return s.client.Set(ctx, s.key(cp), raw, s.ttl).Err()
}

// On a repeated POST only the coordinator's durable completed attempt may
// repair a pending task. The HTTP response remains 409 and no tool runs.
func (a *OrderOperationsAgent) reconcileCompleted(ctx context.Context, id string) error {
	cp, err := a.getHITL().CheckpointStore.LoadCheckpoint(ctx, id)
	if err != nil {
		return err
	}
	if cp.Status != orchestration.CheckpointStatusCompleted || cp.ResumeState == nil || cp.ResumeState.AttemptID == "" {
		return errSupersededApproval
	}
	taskID, _ := cp.UserContext["task_id"].(string)
	task, err := a.getTaskStore().Get(ctx, taskID)
	if err != nil {
		return err
	}
	current, _ := task.Result.(map[string]any)
	if current["status"] != "pending_approval" || current["checkpoint_id"] != id {
		return nil
	}
	raw, err := a.receipts.client.Get(ctx, a.receipts.key(cp)).Bytes()
	if err != nil {
		return err
	}
	var result map[string]any
	if json.Unmarshal(raw, &result) != nil || result["approved_checkpoint_id"] != id || result["terminal_outcome"] != terminalOutcomeRecovered || result["policy_outcome"] != "approval_required" {
		return errors.New("invalid verified recovery receipt")
	}
	audit, _ := result["audit"].(map[string]any)
	if result["resumed_from"] != id || audit["command_executed"] != true || audit["verified"] != true {
		return errors.New("missing recovery verification evidence")
	}
	result["status"] = "completed"
	result["execution_success"] = true
	return a.persistResumeResult(ctx, cp, result)
}

func (a *OrderOperationsAgent) persistResumeResult(ctx context.Context, cp *orchestration.ExecutionCheckpoint, result map[string]any) error {
	// Retry only the idempotent projection. Never retry the approved workflow.
	err := a.updateTaskFromCheckpoint(ctx, cp, result)
	if err != nil && ctx.Err() == nil && !errors.Is(err, errSupersededApproval) {
		return a.updateTaskFromCheckpoint(ctx, cp, result)
	}
	return err
}
