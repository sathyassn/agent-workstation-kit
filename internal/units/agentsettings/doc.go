// Package agentsettings implements the agent-settings setup unit (EPC-009),
// its read-only doctor checks (EPC-022), and the guided manual hand-overs for
// Claude Code instructions routing and Codex folder trust.
//
// This package imports internal/contract only, never internal/engine. Units
// never print and never call os.Exit; they report progress and hand-overs
// through contract.Tx.Emit.
package agentsettings
