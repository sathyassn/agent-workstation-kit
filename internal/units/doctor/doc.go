// Package doctor implements the root-scope host doctor and audit unit
// (EPC-022, contract.UnitDoctor, ScopeRoot on Linux and macOS, stage=audit).
//
// It performs read-only host and unit verification (drift with exit code 6,
// 90-day OS end-of-support warnings, declared-policy checks, memory and host
// health diagnostics, and read-only coordinated reboot plans), writes a
// redacted 0600 full report to the root log folder and a redacted 0600 summary
// to the public export, and supports transactional rollback and retry-safe
// revert.
package doctor
