# Media transfer

## Modified Requirements

### Requirement: Bounded incomplete downloads

The worker SHALL stop after three source transfers that end before their declared size, remain idle for two minutes, or fail source integrity checks, and report an actionable failure. Idle detection SHALL reset whenever source bytes arrive and SHALL NOT impose a total duration limit on a progressing transfer. The server SHALL NOT automatically requeue a job with an actionable failure. Users MAY explicitly retry the failed job after resolving the cause.

#### Scenario: Repeated stalled transfer

- **WHEN** three source download attempts each receive no response or source bytes for two minutes
- **THEN** the worker fails the job with a diagnostic identifying repeated incomplete downloads

#### Scenario: Progressing large transfer

- **WHEN** source bytes continue arriving, even if the transfer takes longer than two minutes overall
- **THEN** the worker continues downloading without applying a total duration limit
