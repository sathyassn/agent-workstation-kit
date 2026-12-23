// Package engine implements the transaction layer (ADR 0005 section 5,
// SPC-001 "Intent, recovery and revert"). An apply backs up every declared
// path, writes durable intent, runs the unit through engine.Tx, verifies,
// and writes a receipt. A failed apply restores its backup. Resume claims
// an interrupted apply, empties its containment, and restores before reapply.
// Client mode uses the account's private journal and an account-local lock.
// It runs user-scoped file operations without profile or plan approval data.
//
// Fault injection: every boundary is a Point. A binary built with the
// faultinject tag kills itself at the point named by WSKIT_FAULT_KILL_AT;
// the release build has no hook.
package engine
