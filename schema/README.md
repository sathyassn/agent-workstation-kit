# Schema

Single-source TOML definitions for machine configuration, validation, generated
Go types and reference documentation.

The JSON schemas cover CLI output. `json/workflow-plan.schema.json` covers
`wskit plan --json` and workflow exports. `json/plan.schema.json` covers an
individual unit's changes. `json/next.schema.json` covers the conductor's
next action and hand-over.

This folder is embedded into `wskit` by `assets.go` at the module root.
