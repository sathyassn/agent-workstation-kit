// Package mcp implements the MCP catalog unit (EPC-012, contract.UnitMCP,
// ScopeUser). It gives Claude Code, Codex, Grok and agy of one account the same
// pinned MCP servers, on Linux and macOS.
//
// The programs write their settings files themselves while they run. So the unit
// never writes such a file as a whole: Settings changes one entry in its text, and
// the journal records each entry on its own.
package mcp
