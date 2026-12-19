# MCP unit: catalog-driven MCP servers across agent config homes

[Documentation home](README.md) · [Linux setup](02-linux-setup.md) · [macOS setup](03-macos-setup.md)

The `mcp` unit (`EPC-012`, user/agent scope, depends on `agent-settings`)
applies reviewed MCP servers from `registry/mcp.toml` to every agent config
home on the workstation.

## What `mcp` manages

- **Pinned catalog (`registry/mcp.toml`):** Every `stdio` server is pinned to
  an exact SemVer version and carries that exact pin in its command arguments
  (floating tags such as `@latest` and version ranges are rejected). Remote
  `http` servers require HTTPS URLs and never store credentials in config files.
- **Chat-account connectors off by default:** Servers with
  `kind = "chat-connector"` are off by default in coding-agent sessions and are
  refused unless `mcp.allow_chat_connectors=on` is explicitly set. For Claude
  Code homes, `disableClaudeAiConnectors` is set to `true` in
  `~/.claude/settings.json` by default (`false` only when opted in).
- **Multi-home application:** Updates `~/.config/wskit/mcp.toml`, merges
  kit-managed `mcpServers` entries into `~/.claude.json` while preserving
  unrelated JSON keys/numbers and user-defined servers, and ensures a managed
  `# BEGIN wskit-mcp` .. `# END wskit-mcp` block in `~/.codex/config.toml`.
- **Sign-in hand-over:** Servers marked `requires_signin = true` emit a
  hand-over event so the person completes interactive OAuth sign-in without
  placing raw tokens in config files.

## How to verify and undo

- **Verify:** Once live CLI wiring lands under `EPC-003`, run
  `wskit mcp add SERVER`, `wskit mcp remove SERVER`, and `wskit mcp verify` to
  confirm the manifest and every agent config home match the plan.
- **Undo:** Once live CLI wiring lands under `EPC-003`, run `wskit mcp revert`.
  Revert pre-validates backups and drift before mutating anything and restores
  every config home byte-for-byte with recorded mode and owner. Revert is
  retry-safe if interrupted mid-way.
