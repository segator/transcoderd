## MODIFIED Requirements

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
