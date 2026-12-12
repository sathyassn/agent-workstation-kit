package lock

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
)

// Release file names, as the release guide lists them.
const (
	SumsFileName      = "SHA256SUMS"
	SignatureFileName = "SHA256SUMS.sig"
	// NamespacePrefix starts the signature namespace; the tag, v plus the
	// version, ends it.
	NamespacePrefix = "wskit-release-"
)

// The release binaries: the only names a SHA256SUMS may list.
const (
	BinaryLinuxAMD64  = "wskit-linux-amd64"
	BinaryLinuxARM64  = "wskit-linux-arm64"
	BinaryDarwinARM64 = "wskit-darwin-arm64"
)

// ReleaseBinaries returns the names a SHA256SUMS may list.
func ReleaseBinaries() []string {
	return []string{BinaryLinuxAMD64, BinaryLinuxARM64, BinaryDarwinARM64}
}

// isReleaseBinary reports whether name is one of ReleaseBinaries.
func isReleaseBinary(name string) bool {
	return slices.Contains(ReleaseBinaries(), name)
}

// parseSums parses a SHA256SUMS strictly: every line is 64 lower-case hex
// digits, two spaces and a release binary name, and ends with a newline;
// names are unique. It returns the digest for each name.
func parseSums(data []byte) (map[string][sha256.Size]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: the file is empty", ErrChecksums)
	}
	if data[len(data)-1] != '\n' {
		return nil, fmt.Errorf("%w: the last line has no newline", ErrChecksums)
	}
	sums := make(map[string][sha256.Size]byte)
	for i, line := range bytes.Split(data[:len(data)-1], []byte("\n")) {
		n := i + 1
		const hexLen = 2 * sha256.Size
		if len(line) < hexLen+3 || line[hexLen] != ' ' || line[hexLen+1] != ' ' {
			return nil, fmt.Errorf("%w: line %d is not \"<sha256>  <name>\"", ErrChecksums, n)
		}
		digest, err := parseLowerHex(line[:hexLen])
		if err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", ErrChecksums, n, err)
		}
		name := string(line[hexLen+2:])
		if !isReleaseBinary(name) {
			return nil, fmt.Errorf("%w: line %d names %q, which is not a release binary", ErrChecksums, n, name)
		}
		if _, dup := sums[name]; dup {
			return nil, fmt.Errorf("%w: line %d names %s a second time", ErrChecksums, n, name)
		}
		sums[name] = digest
	}
	return sums, nil
}

func parseLowerHex(b []byte) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	for _, c := range b {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return digest, fmt.Errorf("the sha256 is not lower-case hex")
		}
	}
	if _, err := hex.Decode(digest[:], b); err != nil {
		return digest, fmt.Errorf("decode sha256: %w", err)
	}
	return digest, nil
}
