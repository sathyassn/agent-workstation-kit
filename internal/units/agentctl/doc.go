// Package agentctl implements the narrow Linux sudo helper installation unit
// (EPC-019, contract.UnitAgentctl, root scope on Linux).
//
// It verifies the root-owned agentctl binary and its parent directories,
// writes /etc/agentctl/config.toml, and atomically installs a visudo-validated
// /etc/sudoers.d/agentctl rule (mode 0440) naming only agentctl with exact
// allowlisted subcommands — never wskit and never wildcards.
package agentctl
