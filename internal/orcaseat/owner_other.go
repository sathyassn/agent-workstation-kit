//go:build !unix

package orcaseat

import "io/fs"

// ownerOf cannot read an owner outside Unix, so nothing is trusted there.
func ownerOf(fs.FileInfo) (int, bool) { return 0, false }

// canWrite cannot check access outside Unix, so nothing is writable there.
func canWrite(string) bool { return false }
