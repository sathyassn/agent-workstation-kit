# Registry

Single-source TOML registries for the kit:

- `units.toml`: unit catalog (domain, stage, privilege, dependencies per OS).
- `platforms.toml`: supported releases, architectures and release evidence.
- `capabilities.toml`: unsupported units and reduced capabilities by OS or topology.
- `presets.toml`: purpose-by-tier presets and best-practice defaults.
- `tools.toml`: each direct Go library and build tool in `go.mod` (managed CLIs
  join later) with its exact version, `go.sum` h1 sum, source, licence and
  security review dates; `internal/registry` checks it against `go.mod`.
- `sources.toml`: curated authoritative vendor documentation and specification
  links per unit, capability, and topic with purpose and review dates;
  `internal/registry` validates it against the unit catalog and projects
  `contract.ExplainSource` entries for `wskit explain UNIT --sources` and unit
  docs pages (EPC-026 AC-3).

This folder is embedded into `wskit` by `assets.go` at the module root.
