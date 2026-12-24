# Design

## Context

The scheduler code on upstream `main` and `v2.17.2` is identical for this path. `failedJobMaintenance` classifies stderr carried by the failed Job event, requeues via `ForceFailed` for failure counts one through ten, and appends `Job/canceled` at count eleven. Each eligible job can be requeued on the first maintenance tick after failure, and its queued event has an empty message. The reported allocation strings are explicit retry matches, regardless of the queue-selection customization. The issue establishes repeatable failures on the reporter's worker and gives no basis to infer how other workers would handle that source. [Upstream scheduler](https://github.com/segator/transcoderd/blob/v2.17.2/server/scheduler/scheduler.go#L896) · [GitHub issue #254](https://github.com/segator/transcoderd/issues/254)

## Goals

- Bound repeated redownloads and encodes while retaining recovery from transient network and memory failures.
- Preserve the failed state and its original diagnostic for inspection and manual action.
- Use the persisted Job events and the existing server configuration and maintenance mechanisms.

## Decisions

1. Register `server.scheduler.failedJobMaxRetries` as an integer CLI flag and map it to the scheduler's YAML field. Reject negatives during scheduler initialization. Two retries give a transient failure two chances to clear and leave a consistently failing job failed after the third failure. The setting controls only automatic recovery of failed jobs.
2. Count the cumulative `Job/failed` events for the job. At failure count `n`, the next automatic retry number is `n` and eligibility requires `n` to be within the configured maximum. Count from the existing event history so upgrades cannot grant each repeatedly failed job a fresh budget. A manual retry bypasses the policy and keeps the history.
3. Use the latest failed Job event's recorded time as the backoff origin. Start at five minutes, double the delay until the one-hour cap, and evaluate eligibility on the existing maintenance ticker. An absolute due time derived from the event survives restarts and avoids per-job timers. Cap the calculation before multiplying long durations.
4. Keep permanent-error precedence and return a bounded cause label from the existing classifier. Explicit RAM or VRAM diagnostics qualify, including the report's allocation messages. A Windows access violation code alone provides no recoverable cause. Use the cause label and `n/limit` in the automatic queued event message so the original failed event retains the full diagnostic.
5. Apply automatic retries by job ID in a repository transaction. Follow the row-lock and reread pattern used by explicit requeue, worker event delivery, and upload finalization. Evaluate the latest Job status, history, and due time under the lock before appending one queued event. A job that has disappeared or moved out of failed state since the scan can be skipped. Use the existing event writer so the state change and reason commit together.

## Risks and Trade-offs

- Historical failures count toward the new default, including failures from manual attempts. This can leave older jobs failed on upgrade, with the original error and the explicit retry action available.
- The maintenance interval adds scheduling latency after the minimum wait. For example, a ten-minute delay becomes eligible on the first scan at or after ten minutes.
- A persistent encoder allocation failure can still use the configured retries. `0` gives operators immediate control over that cost once the server is upgraded.

## Migration Plan

Deploy the server with the new default or supply the desired limit through CLI or YAML. The existing job rows and events provide the state for upgrade and rollback. Rolling back restores the legacy retry policy.
