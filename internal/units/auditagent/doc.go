// Package auditagent implements the agent-scope audit unit (EPC-022,
// contract.UnitAuditAgent, ScopeUser on Linux and macOS).
//
// It runs the S8b agent-account checks (shell, tools, agent-settings, mcp)
// through a dependency-unit verifier (failing closed when not wired), writes a
// redacted non-authoritative summary JSON (never authority for root steps or
// stable tagging), and supports transactional rollback and retry-safe revert.
package auditagent
