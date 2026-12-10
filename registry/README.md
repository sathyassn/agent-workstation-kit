# Registry

Single-source TOML registries for the kit:

- `units.toml`: unit catalog (domain, stage, privilege, dependencies per OS).
- `platforms.toml`: supported releases, architectures and release evidence.
- `capabilities.toml`: unsupported units and reduced capabilities by OS or topology.
- `presets.toml`: purpose-by-tier presets and best-practice defaults.
- `sources.toml`: curated authoritative reference links and rationale per unit,
  setting, and topic, with purpose and last-verified dates.
- `tools.toml`: each direct Go library and build tool in `go.mod` (managed CLIs
  join later) with its exact version, `go.sum` h1 sum, source, licence and
  security review dates; `internal/registry` checks it against `go.mod`.

This folder is embedded into `wskit` by `assets.go` at the module root.
