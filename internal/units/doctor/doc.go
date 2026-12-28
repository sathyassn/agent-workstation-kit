// Package doctor holds the health check of the kit and an older audit unit
// (EPC-022, contract.UnitDoctor).
//
// ReadHealth is the health check. It asks every part for its status, looks at
// the end of support of the system and at crash reports, and changes nothing.
//
// Unit is the older audit unit (ScopeRoot on Linux and macOS, stage=audit). No
// command uses it in this version. It performs read-only host and unit verification (drift with exit code 6,
// 90-day OS end-of-support warnings, declared-policy checks, memory and host
// health diagnostics, and read-only coordinated reboot plans), writes a
// redacted 0600 full report to the root log folder and a redacted 0600 summary
// to the public export, and supports transactional rollback and retry-safe
// revert.
package doctor
