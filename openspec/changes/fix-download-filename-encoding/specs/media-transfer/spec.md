## MODIFIED Requirements

### Requirement: Assignment-checked download
`GET /api/v1/download?uuid=<id>` SHALL serve the source only while the job is `started` and the `workerName` header matches the assigned worker. Updated workers SHALL send the assignment identity and the server SHALL reject a stale identity. Its `Content-Disposition` filename SHALL use valid RFC 5987 UTF-8 encoding so workers can recover the original filename, including names with characters reserved by MIME parameter syntax.

#### Scenario: Assigned worker
- **WHEN** the assigned worker requests a started job
- **THEN** the server returns HTTP 200 with file bytes, `Content-Length`, and a parseable `Content-Disposition` filename equal to the original filename

#### Scenario: Different worker
- **WHEN** another worker requests the file without an assignment identity
- **THEN** the API returns HTTP 403

#### Scenario: Missing source file
- **WHEN** the source file of an otherwise eligible job no longer exists
- **THEN** the API returns HTTP 404

#### Scenario: Stale assignment identity
- **WHEN** a request identifies an expired assignment
- **THEN** the server explicitly rejects it even if the same worker name owns the new assignment

#### Scenario: Filename contains MIME separators or URL-reserved characters
- **WHEN** the assigned worker requests a source whose filename contains characters such as semicolon, percent, plus, hash, or spaces
- **THEN** the response uses valid RFC 5987 UTF-8 encoding and the worker can recover the exact original filename
