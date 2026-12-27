// Package wskit embeds the repository's static data folders so internal
// packages can read schemas, registries, dotfiles and templates from the
// compiled binary.
package wskit

import (
	"embed"
	"io/fs"
)

//go:embed all:schema
var schemaFS embed.FS

//go:embed all:registry
var registryFS embed.FS

//go:embed all:dotfiles
var dotfilesFS embed.FS

//go:embed all:templates
var templatesFS embed.FS

// The runaway watch: its program and its macOS start file.
//
//go:embed scripts/agent-runaway-watchdog.py config/launchd/agent-runaway-watchdog.plist.tmpl
var runawayWatchFS embed.FS

// RunawayWatchFS returns the embedded watch program and its macOS start file
// template, under their repository paths.
func RunawayWatchFS() fs.FS {
	return runawayWatchFS
}

//go:embed agentctl/agentctl agentctl/agentctl-session agentctl/agentctl-observe agentctl/agentctl-policy
var agentctlFS embed.FS

//go:embed config/packages.toml config/mise.toml
var configFS embed.FS

//go:embed scripts/install-mise.py config/mise-bootstrap.toml
var miseInstallerFS embed.FS

// SchemaFS returns the embedded schema/ directory tree.
func SchemaFS() fs.FS {
	return schemaFS
}

// RegistryFS returns the embedded registry/ directory tree.
func RegistryFS() fs.FS {
	return registryFS
}

// DotfilesFS returns the embedded dotfiles/ directory tree.
func DotfilesFS() fs.FS {
	return dotfilesFS
}

// ConfigFS returns the lists of programs in config/. The scripts read the same
// files, so every program and version stands in one place.
func ConfigFS() fs.FS {
	return configFS
}

// MiseInstallerFS returns the installer of mise for Ubuntu, and the version and
// checksums that it takes.
func MiseInstallerFS() fs.FS {
	return miseInstallerFS
}

// TemplatesFS returns the embedded templates/ directory tree.
func TemplatesFS() fs.FS {
	return templatesFS
}

// AgentctlFS returns the four programs of the embedded agentctl/ directory.
func AgentctlFS() fs.FS {
	return agentctlFS
}
