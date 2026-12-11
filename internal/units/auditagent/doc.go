// Package auditagent implements the agent-scope audit unit (EPC-022,
// contract.UnitAuditAgent, ScopeUser on Linux and macOS).
//
// It runs the S8b agent-account checks (shell, tools, agent-settings, mcp),
// writes a redacted public-export summary JSON, gates stable tagging on a
// verified export, and supports transactional rollback and retry-safe revert.
package auditagent
