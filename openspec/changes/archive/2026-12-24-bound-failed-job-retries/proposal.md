# Proposal

## Why

The upstream scheduler treats the SVT-AV1 allocation diagnostics in GitHub issue #254 as recoverable. A repeatable failure can trigger ten more downloads and encode attempts before the job is canceled, and the automatic queue events give the operator no reason for the retry. [GitHub issue #254](https://github.com/segator/transcoderd/issues/254)

## What Changes

- Add `server.scheduler.failedJobMaxRetries`, defaulting to two retries. A value of `0` disables automatic retries of failed jobs.
- Wait at least five minutes after the first failure, then double the delay after each subsequent failure up to one hour. Requeue on the next eligible maintenance pass.
- Keep jobs `failed` when they reach the limit so operators can inspect the last error and retry manually. Include the classified cause and retry number in each automatic `Job/queued` event.

## Capabilities

### New Capabilities

### Modified Capabilities

- `maintenance-and-recovery` bounds classified failure retries and makes the requeue reason visible in job history.

## Impact

- Applies to server scheduler configuration and failed-job maintenance. Existing job events supply the retry history and timing across server restarts.
