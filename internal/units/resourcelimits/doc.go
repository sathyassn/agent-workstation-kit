// Package resourcelimits implements the "resource-limits" root-scope unit
// (EPC-010, TSK-030 and TSK-031): the Linux machine-wide memory and CPU
// ceiling for agent work in a dedicated agent-work.slice under agent.slice,
// sized by the reserve-based formula in ADR 0005 section 7a, with systemd-oomd
// pressure handling or a documented fallback, plus swap (MemorySwapMax and
// vm.swappiness), zram sizing, the /tmp policy (disk-backed or cache
// redirection off tmpfs), and disk free-space floors with cleanup guidance.
package resourcelimits
