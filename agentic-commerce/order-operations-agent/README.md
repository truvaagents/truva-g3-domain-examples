# Order Operations Agent

This is the single agent in the Agentic Commerce capability demo. It receives
ordinary HTTP order-risk events, persists Redis tasks, binds the
`order-operations/evidence-grounded-recovery` skill, coordinates discovered
tools, and exposes framework HITL endpoints for the synthetic mutation. The
order-risk webhook is registered as an internal typed capability, while task
and HITL control routes remain infrastructure handlers.

Framework initialization owns discovery and starts one lifecycle-managed
runtime. That runtime initializes the orchestrator catalog before it starts the
worker pool, and `/ready` remains unavailable until this boundary succeeds.
The [resume adapter](recovery_resume.go) uses the framework's
`ResumeCoordinator` and adds a checkpoint-bound proof for Commerce Core.
The [handler](event_processor.go) writes the outcome back to the original
task. A second resume after successful completion returns HTTP 409.

If the checkpoint completed but the task still shows `pending_approval`,
repeat the resume request once with the same checkpoint ID. The agent can
repair the task from the verified result saved in Redis for that exact
attempt. It returns HTTP 409 without running the order command again.
Read the original task to confirm the repair. If the receipt is missing
or expired, the agent cannot confirm the result. Inspect the order and
execution history before taking further action.

## Resume outcomes

When an earlier policy evaluation failed, its history survives approval.
If only historical steps failed and the approved recovery and notification
are confirmed, the resume endpoint returns HTTP 409 with these fields.

```json
{
  "status": "recovered_with_prior_failure",
  "terminal_outcome": "recovered",
  "execution_success": false,
  "retryable": false
}
```

The task records the verified order change. The checkpoint retains its
approval because the combined execution failed. Do not repeat the order.
A replay also returns 409 and cannot run the command again. Other failures
can return different errors. Check the original task before retrying.

If the command was verified but the
notification failed, the task still records `terminal_outcome=recovered`.
Check `execution_success` and `audit.notification_status` separately. Do not
repeat a verified recovery to resend a notification. For `replan_required`,
follow the [stale approval scenarios](../scenarios/README.md#policy-changed-during-hitl).

Use the parent [`setup.sh`](../setup.sh) for every build and deployment action.
This directory was bootstrapped from `truva-g3/examples/my-async-agent`; the template was
not modified and this component deliberately has no child deployment script.
