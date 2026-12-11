// Package workloads implements the agent workloads setup unit (EPC-019,
// contract.UnitWorkloads, ScopeRoot on Linux and ScopeUser on macOS).
//
// It enforces rootless container security invariants (forbidding root-equivalent
// docker group membership and requiring /etc/subuid and /etc/subgid on Linux),
// verifies root-owned runtime binaries and parent directories, manages runtime
// state via StateProvider, and writes the kit workloads record with retry-safe
// interrupted revert.
package workloads
