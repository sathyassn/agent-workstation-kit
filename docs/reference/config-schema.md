# Configuration schema reference (Schema 4)

[Documentation home](../README.md)

Generated from `internal/schema/v4` (`EPC-025`, schema library scope; CLI wiring for `wskit config explain` and `interview` follows under `EPC-003`). Do not edit by hand; update `internal/schema/v4/schema.go` and regenerate.

## Precedence layers

1. `default` (built-in schema default)
2. `derived` (computed from purpose, tier, topology, or host OS)
3. `preset` (named preset defaults)
4. `file` (`--config` TOML file)
5. `cli` (`--set`, `--add`, `--remove`, or `--answers` / interview)

Secrets are never stored in configuration files (`ErrSecretForbidden`).

## Fields

| Key | Type | Default / Source | Risk | Why |
|---|---|---|---|---|
| `purpose` | `string` | `developer` | low | Selects workstation role defaults and preset unit set. |
| `tier` | `string` | `standard` | medium | Selects preset unit tier (minimal, standard, or full). |
| `topology` | `string` | derived | high | Derived from purpose (developer=single, agent-host=separate). |
| `machine.name` | `string` | derived | low | Technical hostname derived from purpose and tier. |
| `accounts.admin` | `string` | derived | high | Human administrator account name. |
| `accounts.agent` | `string` | derived | high | Dedicated non-root agent execution account. |
| `mesh_vpn.hostname` | `string` | derived | low | Mesh-VPN node name derived from machine.name. |
| `mesh_vpn.tags` | `list` | derived | medium | Mesh-VPN ACL tags derived from purpose and tier. |
| `mesh_vpn.auth_method` | `string` | `interactive` | medium | Interactive sign-in avoids storing reusable auth keys. |
| `mesh_vpn.accept_routes` | `bool` | `false` | medium | Keep subnet route acceptance off unless required. |
| `mesh_vpn.use_exit_node` | `bool` | `false` | medium | Keep exit-node routing off by default. |
| `remote_desktop.mode` | `string` | `none` | medium | Remote desktop remains off unless explicitly chosen. |
| `system.timezone` | `string` | derived | low | Host timezone derived from the OS. |
| `system.locale` | `string` | derived | low | Host locale derived from the OS. |
| `git.name` | `string` | prompted (no default) | low | Commit author name; never guessed by the kit. |
| `git.email` | `string` | prompted (no default) | low | Commit author email; never guessed by the kit. |
| `tools.enabled` | `list` | empty | low | Optional agent CLI tools enabled for this machine. |
| `mcp.enabled` | `list` | empty | medium | Optional MCP servers enabled for this machine. |
| `agent_settings.login_used_by` | `string` | `person` | high | Who uses the login: `person` or `agents-only`. Only with `agents-only` do the agent programs run commands without a question first. With `person`, their asking mode is stored. |
