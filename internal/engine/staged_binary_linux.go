package engine

// Linux POSIX ACL grants outside the owner are subject to the group mode
// mask already checked by checkStagedMode.
func checkStagedACL(int, string) error { return nil }
