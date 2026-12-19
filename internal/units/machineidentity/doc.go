// Package machineidentity implements the "machine-identity" system-scope unit
// (EPC-014): validates and applies hostnames through the Linux hostnamectl and
// macOS scutil StateProviders via tx.SetState, manages the Linux /etc/hosts
// loopback block while refusing non-loopback conflicts, verifies live state,
// and supports retry-safe revert.
package machineidentity
