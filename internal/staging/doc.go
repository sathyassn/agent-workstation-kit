// Package staging implements release staging and safe release pruning for
// wskit under /opt/agent-workstation-kit/releases/<version>/ (ADR 0005 section 9,
// EPC-026 AC-2).
//
// Stage verifies every file's SHA-256 checksum before staging, enforces root
// ownership and no group/world-write permissions along the entire release and
// current symlink chain, and swaps current atomically. Prune refuses to remove
// any release referenced by current, an advertised rollback point, or an armed
// dead-man timer.
package staging
