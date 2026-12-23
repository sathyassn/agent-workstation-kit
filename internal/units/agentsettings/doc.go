// Package agentsettings implements the user-scope agent settings unit
// (EPC-009, contract.UnitAgentSettings, ScopeUser on Linux and macOS,
// stage=agent, depends=[tools]).
//
// It applies declared no-prompts defaults and narrow sandbox exceptions across
// every configured Claude Code, Codex, Grok, and agy home (leaving the agent
// manager's own Codex runtime home untouched), sets the Claude instructions
// route by default, provides owner-allowlisted Codex folder-trust sync and
// exact-path Claude Linux sandbox placeholder inspection/removal, verifies
// effective agy mode, and supports rollback and retry-safe interrupted revert.
package agentsettings
