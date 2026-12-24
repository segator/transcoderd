# Tasks

## 1. Server configuration and classification

- [x] 1.1 Register and validate `server.scheduler.failedJobMaxRetries`. Document the CLI and YAML setting, default, disable value, and upgrade behavior in `openspec/CONFIGURATION.md`. Verify the default, explicit zero, positive override, and rejection of negative values.
- [x] 1.2 Return a concise cause from the failure classifier. Extend scheduler classification tests with the allocation diagnostics and crash code from #254, the crash code alone, memory and network failures, and deterministic error precedence.

## 2. Failed-job maintenance

- [x] 2.1 Derive the retry number and due time from persisted failed Job events. Test with a controlled time source just before and at the delay boundary, with a large failure count, and with a recreated scheduler reading existing history.
- [x] 2.2 Recheck eligibility under the job row lock and append the queued event with its cause and retry number. Exercise successive SVT-AV1 failures through the default limit, confirm the third failure remains visible, and verify that concurrent or repeated maintenance cannot queue the same failure twice. Use a PostgreSQL test for the row-lock and persisted event behavior.
- [x] 2.3 Verify that an operator can still explicitly queue a failed job during backoff, with retries disabled, and after exhaustion. Cover the existing stale assignment timeout with automatic failed-job retries disabled.

## 3. Verification

- [x] 3.1 Run the server scheduler, repository, and web tests plus the targeted PostgreSQL integration test. Check the delivered behavior against the delta and run `openspec validate --all --strict`.

## Workflow follow-up

- Archive after implementation review and verify the resulting `maintenance-and-recovery` capability.
