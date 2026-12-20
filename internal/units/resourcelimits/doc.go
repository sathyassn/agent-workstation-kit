// Package resourcelimits implements the resource-limits unit (EPC-010, TSK-045):
// reserve-based sizing with a refined non-reclaimable p95 baseline, MemoryHigh
// throttling with a real gap to MemoryMax, MemoryLow desktop protection,
// isolated per-job scopes with systemd-oomd targeting, kill/stop logging and
// surfacing with resume commands, and an opt-in pressure-freeze gate backed by
// hang-risk research.
package resourcelimits
