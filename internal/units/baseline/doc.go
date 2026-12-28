// Package baseline implements the "baseline" unit (EPC-005, TSK-019): it
// captures a machine's pre-kit (or as-found) state once through the state
// providers, computes the canonical state digest, writes the immutable
// baseline record through contract.Tx without ever overwriting an existing
// baseline, and publishes the non-secret public receipt for root baselines.
// HostCollector reads the real machine. An approved undo removes the root
// baseline while no other administrator part is applied.
package baseline
