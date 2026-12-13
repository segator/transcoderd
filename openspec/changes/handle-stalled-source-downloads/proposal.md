# Proposal

## Why

A source download can remain in `Downloading` forever when the HTTP connection stays open but stops delivering bytes. The worker currently waits inside the response read and does not reach its retry logic.

## What Changes

- Cancel a source download attempt after two minutes without receiving bytes, including while waiting for response headers.
- Retry stalled attempts and fail with the existing actionable incomplete-download error after three stalled or truncated transfers.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `media-transfer`: bound idle source transfers while keeping large downloads unbounded by total duration.

## Impact

The worker's source download step and media-transfer behavior. No configuration or wire protocol changes.
