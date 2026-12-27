package platform

// ProcessEntry is one process from a snapshot of the process table.
type ProcessEntry struct {
	Identity ProcessIdentity
	Parent   int
	Group    int
	// Exited marks a process that has ended and only waits for its parent to
	// collect it.
	Exited bool
}
