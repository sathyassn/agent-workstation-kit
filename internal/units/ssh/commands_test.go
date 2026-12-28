package ssh

import (
	"regexp"
	"strings"
	"testing"
)

// TestCheckScriptAbsoluteTools: the check runs as root, so it names each tool by its
// full path and never lets a search path pick one, such as a program in a
// /usr/local/bin that Homebrew's account owns on an Intel Mac.
func TestCheckScriptAbsoluteTools(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"/usr/bin/mktemp -d", "/bin/rm -rf", "/bin/rmdir", "/bin/mkdir -m", "/bin/mkdir -p"} {
		if !strings.Contains(checkScript, want) {
			t.Errorf("the check does not run %s", want)
		}
	}
	bare := regexp.MustCompile(`(^|[\s;|&(]|\$\()(rm|rmdir|mkdir|mktemp|cat|chmod|chown|mv|cp|ln)\s`)
	for _, script := range []string{checkScript, reloadScript} {
		if m := bare.FindString(script); m != "" {
			t.Errorf("a script runs a tool by its bare name: %q", m)
		}
	}
}
