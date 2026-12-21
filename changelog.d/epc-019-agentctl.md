### Added

- `agentctl` unit (`internal/units/agentctl/`, `docs/agentctl.md`, EPC-019): adds the Linux root-scope Go `agentctl` unit for `contract.UnitAgentctl`, verifying root-owned binaries and parent directories, enforcing AC-1 sudoers invariants (naming only `agentctl` with exact allowlisted subcommands, never `wskit` or wildcards), validating with `visudo -c -f` before atomic `0440` installation, and supporting retry-safe interrupted revert.
  ([#141](https://github.com/sathyassn/agent-workstation-kit/pull/141))
