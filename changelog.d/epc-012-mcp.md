### Added

- MCP catalog unit (`internal/units/mcp/`, `registry/mcp.toml`, `docs/mcp.md`, EPC-012): implements `contract.UnitMCP` (`ScopeUser`, depends on `agent-settings`) applying exact-version-pinned `stdio` and HTTPS `http` MCP servers across `~/.config/wskit/mcp.toml`, `~/.claude.json` (preserving unrelated JSON keys, numbers, and user servers), and `~/.codex/config.toml` (`# BEGIN wskit-mcp` .. `# END wskit-mcp`); keeps chat-account connectors off by default unless explicitly opted in; emits sign-in hand-overs for interactive OAuth servers; and proves real-engine apply, verify, and interrupted multi-home revert.
  ([#140](https://github.com/sathyassn/agent-workstation-kit/pull/140))
