### Added

- `doctor` unit (`internal/units/doctor/`, `docs/doctor.md`, EPC-022): adds the `ScopeRoot` Go `doctor` unit for `contract.UnitDoctor` on Linux and macOS (`stage=audit`), committing masked `0600` full root log + redacted public export output on disk (AC-7 per-run `<run-id>/` directory layout deferred to a follow-up task), surfacing drift with `adopt`/`re-apply`/`ignore` choices and exit-6 `ReadDriftError` (for `EPC-003` CLI wiring), 90-day OS end-of-support warnings, declared-policy and host-health evaluators, read-only coordinated reboot plans, fail-closed `AuditProvider` and root path trust checks, and interrupted-revert recovery.
  ([#147](https://github.com/sathyassn/agent-workstation-kit/pull/147))
