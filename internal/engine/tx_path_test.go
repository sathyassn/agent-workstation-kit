package engine

import (
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// TestToolEnvRootPathHasNoUsrLocal: a root transaction finds no tool in
// /usr/local, which another account can own on an Intel Mac. A user
// transaction keeps the full search path.
func TestToolEnvRootPathHasNoUsrLocal(t *testing.T) {
	t.Parallel()
	none := func(string) (string, bool) { return "", false }
	for name, c := range map[string]struct {
		root         bool
		scope        contract.Scope
		wantUsrLocal bool
	}{
		"root process":   {root: true, scope: contract.ScopeUser},
		"root scope":     {root: false, scope: contract.ScopeRoot},
		"user, not root": {root: false, scope: contract.ScopeUser, wantUsrLocal: true},
	} {
		isRoot := c.root
		tr := &tx{
			e:    &Engine{opts: Options{LookupEnv: none, isRoot: func() bool { return isRoot }}},
			desc: contract.Description{Scope: c.scope},
		}
		var path string
		for _, kv := range tr.toolEnv(nil) {
			if v, ok := strings.CutPrefix(kv, "PATH="); ok {
				path = v
			}
		}
		if path == "" {
			t.Fatalf("%s: no PATH", name)
		}
		if got := strings.Contains(path, "/usr/local"); got != c.wantUsrLocal {
			t.Errorf("%s: PATH = %q, names /usr/local: %t, want %t", name, path, got, c.wantUsrLocal)
		}
	}
}
