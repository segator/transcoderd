# Tasks

## 1. Bound stalled source downloads

- [x] 1.1 Cancel a source request attempt after two minutes without response or body progress.
- [x] 1.2 Count repeated stalls against the existing incomplete-transfer budget and return its actionable failure.
- [ ] 1.3 Add and run focused regression coverage for a stalled response and a progressing transfer.
- [ ] 1.4 Validate with `openspec validate --all --strict` and relevant worker step tests.
