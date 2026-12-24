# Maintenance and recovery

## Purpose

Define the server's periodic handling of missing sources, timed-out assignments, recoverable failures, stale progress, and a worker's local restart recovery.

## Requirements

### Requirement: Periodic job maintenance
The server SHALL run job maintenance at `server.scheduler.scheduleTime`, whose registered default is five minutes. A maintenance pass SHALL inspect queued, failed, and assigned or started jobs.

#### Scenario: Missing queued source
- **WHEN** maintenance finds that a queued job's source file no longer exists
- **THEN** it appends `Job/failed` with a missing-source message

### Requirement: Assignment timeout
The server SHALL requeue an assigned or started job whose last job event is older than `server.scheduler.jobTimeout`, whose registered default is 24 hours. It SHALL record cancellation of the old assignment before the new queued event.

#### Scenario: Assignment exceeds timeout
- **WHEN** the last job event of an assigned or started job is older than the configured timeout
- **THEN** the server appends `Job/canceled` followed by `Job/queued`

### Requirement: Classified failure retry
The server SHALL automatically requeue failed jobs only for an explicit recoverable cause after the required delay and within the failure limit. `server.scheduler.failedJobMaxRetries` SHALL default to `2`, accept nonnegative integers, and disable automatic failed-job retries at `0`. Negative values SHALL fail server startup. Each automatic `Job/queued` event SHALL record the classified cause and the retry number against the configured limit.

#### Scenario: Recoverable failure
- **WHEN** a job is still failed for a classified recoverable cause, its cumulative number of `Job/failed` events is at most the positive configured limit, and its retry delay has elapsed
- **THEN** the next maintenance pass appends one `Job/queued` event for the same job with the classified cause and the retry number given by the failure count

#### Scenario: Delay before retry
- **WHEN** a recoverable failure is within the configured limit
- **THEN** it remains failed until at least five minutes after the latest `Job/failed` event for the first failure, ten minutes for the second, and twice the previous delay for each subsequent failure up to one hour

#### Scenario: History survives restart and upgrade
- **WHEN** maintenance evaluates a previously failed job after a server restart or upgrade
- **THEN** it uses the job's existing `Job/failed` history and the latest failure timestamp to determine whether the job is due and within the limit

#### Scenario: Excessive failures
- **WHEN** a failed job has more `Job/failed` events than the configured positive limit
- **THEN** the job remains failed with its last failure message and is eligible for the existing explicit retry action

#### Scenario: Automatic failed-job retries disabled
- **WHEN** `server.scheduler.failedJobMaxRetries` is `0`
- **THEN** failed-job maintenance leaves failed jobs in place and the existing explicit retry action remains available

#### Scenario: Explicit retry during delay or after exhaustion
- **WHEN** an operator explicitly retries a failed job during backoff or after the limit is reached
- **THEN** the normal explicit retry path can queue it immediately and preserves the existing failure history

#### Scenario: Unclassified failure
- **WHEN** the failure message is unclassified, including a native crash code without a recoverable diagnostic
- **THEN** maintenance leaves the job failed

#### Scenario: Incidental codec warning
- **WHEN** a failed encode log contains a codec-probe warning, generic encoder-parameter hint or source stream listing without an explicit recoverable cause
- **THEN** maintenance leaves the job failed

#### Scenario: Deterministic subtitle or color error
- **WHEN** an unsupported subtitle, invalid subtitle input or invalid color configuration causes failure alongside a recoverable-looking diagnostic
- **THEN** maintenance leaves the job failed

#### Scenario: Resource allocation failure
- **WHEN** encoding explicitly fails to allocate RAM or VRAM without a deterministic input failure, including when the diagnostic accompanies a native crash code
- **THEN** maintenance treats the allocation failure as recoverable under the configured limit and delay

### Requirement: Stale progress cleanup
The server SHALL inspect progress entries approximately every minute and delete those whose last update is older than 24 hours.

#### Scenario: Abandoned progress
- **WHEN** a progress entry has not been updated for more than 24 hours
- **THEN** it is removed during the next progress-maintenance pass

### Requirement: Persist local worker context
The worker SHALL persist a JSON job context including the job ID, current event, pending notification, source information, output information when present, and working directory. It SHALL atomically persist each pending notification before transmission and retain it until acknowledged.

#### Scenario: Phase event published
- **WHEN** the worker publishes a task event for an active job
- **THEN** the job context is written to its workspace for restart recovery

#### Scenario: A response is lost
- **WHEN** the server response to a notification is not received
- **THEN** the pending event remains available for an identical retry after restart

### Requirement: Resume local job contexts
At startup, the worker SHALL validate each recoverable JSON context against the server before counting it as active or enqueuing its recorded phase. The authenticated job lookup SHALL return HTTP 404 for a missing job. Pending notifications SHALL be reconciled before further phase events are created.

#### Scenario: Context from earlier run
- **WHEN** the server confirms the saved assignment is still started on the same worker
- **THEN** the worker counts it as active and queues the appropriate phase using the acknowledged event sequence

#### Scenario: Expired or missing assignment
- **WHEN** the job has been requeued, reassigned, ended, or removed
- **THEN** the worker discards the stale local context and its job workspace without publishing an event for that assignment

#### Scenario: Server temporarily unavailable
- **WHEN** the worker cannot determine the current assignment due to a lookup failure
- **THEN** it keeps the local context intact and retries the lookup until it succeeds or shutdown is requested

#### Scenario: Pending event after restart
- **WHEN** the worker restarts with an unacknowledged notification for its current assignment
- **THEN** it retransmits the identical event and records the acknowledgement before continuing
