### Added

- `audit-agent` unit (`internal/units/auditagent/`, `docs/audit-agent.md`, EPC-022): adds the `ScopeUser` Go `audit-agent` unit for `contract.UnitAuditAgent` on Linux and macOS, verifying upstream S8b units (`shell`, `tools`, `agent-settings`, `mcp`) via a fail-closed `DependencyVerifier` interface, enforcing non-root account and path-trust guards, reporting a `Plan` blocker when the export parent directory is missing (matching `engine.Engine` until `EPC-005`), writing a redacted non-authoritative summary JSON (never authority for root steps or `stable` tagging), and covering rollback and interrupted revert.
  ([#146](https://github.com/sathyassn/agent-workstation-kit/pull/146))
