package lock

import (
	"bytes"
	"fmt"
	"strings"
)

// SignersPath is the fleet file, relative to the fleet root, that pins the
// trusted release signer. It is reviewed like any fleet file and is never
// taken from a release.
const SignersPath = "policy/allowed_signers"

// SignerIdentity is the principal the release is signed for, as the release
// guide's ssh-keygen -Y verify -I argument names it.
const SignerIdentity = "wskit-release"

// checkSigners accepts an allowed_signers file that holds exactly one
// principal line, for wskit-release, with no options: the form the release
// guide derives from the public release key. Blank lines and # comments are
// allowed around it. The bytes are passed to the verifier unchanged.
func checkSigners(data []byte) error {
	var found int
	for i, raw := range bytes.Split(data, []byte("\n")) {
		line := strings.TrimSpace(string(raw))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		found++
		if found > 1 {
			return fmt.Errorf("%w: line %d is a second principal line; exactly one is allowed", ErrSignerFile, i+1)
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return fmt.Errorf("%w: line %d is not \"%s <key-type> <key>\"", ErrSignerFile, i+1, SignerIdentity)
		}
		if fields[0] != SignerIdentity {
			return fmt.Errorf("%w: line %d names principal %q, want %q", ErrSignerFile, i+1, fields[0], SignerIdentity)
		}
		if !hasKeyType(fields[1]) {
			return fmt.Errorf("%w: line %d has options or no key type after the principal", ErrSignerFile, i+1)
		}
	}
	if found == 0 {
		return fmt.Errorf("%w: no %s principal line", ErrSignerFile, SignerIdentity)
	}
	return nil
}

// hasKeyType reports whether field starts with an OpenSSH public key type
// prefix, as the second field of a signer line without options does.
func hasKeyType(field string) bool {
	for _, prefix := range []string{"ssh-", "ecdsa-sha2-", "sk-"} {
		if strings.HasPrefix(field, prefix) && len(field) > len(prefix) {
			return true
		}
	}
	return false
}
