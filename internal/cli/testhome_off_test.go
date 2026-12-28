//go:build !wskit_testhome

package cli

import (
	"bytes"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
)

// TestOrdinaryBuildRefusesMismatchedHOME verifies that without the
// wskit_testhome build tag, testAccountHomeOverride stays empty and a command
// that recovers or writes stops immediately when HOME differs from the system
// account home.
func TestOrdinaryBuildRefusesMismatchedHOME(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sysHome := filepath.Join(root, "sys-home")
	otherHome := filepath.Join(root, "other-home")
	uid := 502
	opts := Options{
		Stdin:   strings.NewReader(""),
		Version: testVersion,
		Getenv: func(k string) string {
			if k == homeEnv {
				return otherHome
			}
			return ""
		},
		AgentPlacement: &AgentPlacementHooks{
			UID: &uid,
			LookupUID: func(id string) (*user.User, error) {
				if id == "502" {
					return &user.User{Username: "agent", Uid: "502", Gid: "502", HomeDir: sysHome}, nil
				}
				return nil, user.UnknownUserIdError(uid)
			},
		},
	}
	if got := testAccountHomeOverride(opts); got != "" {
		t.Fatalf("ordinary build testAccountHomeOverride = %q, want empty", got)
	}
	var out, errOut bytes.Buffer
	opts.Stdout, opts.Stderr = &out, &errOut
	err = Execute(t.Context(), []string{"resume", "--restore-only"}, opts)
	if ExitCodeFor(err) != contract.ExitRefused {
		t.Fatalf("ordinary build resume with mismatched HOME exit = %d (%v), want %d", ExitCodeFor(err), err, contract.ExitRefused)
	}
	want := "HOME points to " + otherHome + ", but the home of this account is " + sysHome + ". Start the command again with HOME set to " + sysHome + "."
	if !strings.Contains(errOut.String(), want) {
		t.Fatalf("stderr = %q, want %q", errOut.String(), want)
	}
}
