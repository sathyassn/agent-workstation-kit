// Package workloads implements the agent workloads setup unit (EPC-019,
// contract.UnitWorkloads, ScopeRoot on Linux and ScopeUser on macOS).
//
// It enforces rootless container security invariants (forbidding root-equivalent
// docker group membership and requiring /etc/subuid and /etc/subgid on Linux),
// verifies trusted runtime binaries and parent directories, writes the kit
// workloads record, and performs verify-only runtime readiness checks with
// operator hand-overs when a rootless runtime is not yet ready.
package workloads
