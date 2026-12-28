package cli

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
)

// A preview says "blocked" exactly when the apply after it refuses, with the same
// reason, and it still ends with 0.
func TestThePreviewNamesWhatTheApplyRefuses(t *testing.T) {
	edit := func(h *recoveryHome, name string) func(t *testing.T) {
		return func(t *testing.T) { h.write(t, name, h.read(t, name)+"# mine\n") }
	}
	for name, tc := range map[string]struct {
		part    string
		applied bool // before the change
		change  func(h *recoveryHome) func(t *testing.T)
		code    contract.ExitCode
		reason  string
	}{
		"nothing is in the way": {part: "runtimes"},
		"the own file of a person": {
			part: "runtimes", code: contract.ExitRefused, reason: "Move it away first",
			change: func(h *recoveryHome) func(t *testing.T) {
				return func(t *testing.T) { h.write(t, miseConfig, ownMiseConfig) }
			},
		},
		"edited since the last apply": {
			part: "runtimes", applied: true, code: contract.ExitDriftFound, reason: "`wskit runtimes revert` shows",
			change: func(h *recoveryHome) func(t *testing.T) { return edit(h, miseConfig) },
		},
		"deleted since the last apply": {
			part: "runtimes", applied: true, code: contract.ExitDriftFound, reason: "`wskit runtimes revert` shows",
			change: func(h *recoveryHome) func(t *testing.T) {
				return func(t *testing.T) {
					if err := os.Remove(h.path(miseLock)); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		"applied and as it was": {part: "runtimes", applied: true},
		"own lines beside the block of shell": {
			part: "shell", applied: true,
			change: func(h *recoveryHome) func(t *testing.T) { return edit(h, ".zshrc") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRuntimesHome(t).recoveryHome
			apply := []string{tc.part, "apply", "--apply"}
			if tc.applied {
				h.ok(t, apply...)
			}
			if tc.change != nil {
				tc.change(h)(t)
			}
			for _, preview := range [][]string{{tc.part, "plan"}, {tc.part, "apply"}} {
				h.unchanged(t, func() {
					out := h.ok(t, preview...)
					if got := strings.Contains(out, "  blocked: "); got != (tc.reason != "") {
						t.Errorf("wskit %s says blocked = %t:\n%s", strings.Join(preview, " "), got, out)
					}
					says(t, out, tc.reason)
				})
			}
			if tc.reason == "" {
				h.ok(t, apply...)
				return
			}
			h.unchanged(t, func() { h.fails(t, tc.code, []string{"wskit changed nothing", tc.reason}, apply...) })
		})
	}
}

// noManager is an account that nobody signed in to.
type noManager struct{ engine.Containment }

func (noManager) HasUserManager(context.Context) bool { return false }

// atTheScreen says whether the account of a Mac is signed in there. err is an answer
// that says neither.
type atTheScreen struct {
	engine.Containment
	in  bool
	err error
}

func (a atTheScreen) SignedIn(context.Context) (bool, error) { return a.in, a.err }

// On a Mac launchd starts the programs of an account only in its session at the screen.
// Over SSH alone, each part that starts one says so in the preview and before the first
// step. Without a program to start, nothing is in the way.
func TestPartsThatNeedTheScreenOfAMac(t *testing.T) {
	for part, home := range map[string]func(t *testing.T) *recoveryHome{
		"runtimes":      func(t *testing.T) *recoveryHome { t.Helper(); return newRuntimesHome(t).recoveryHome },
		"tools":         func(t *testing.T) *recoveryHome { t.Helper(); return newToolsHome(t).recoveryHome },
		"packages-user": func(t *testing.T) *recoveryHome { t.Helper(); return newBrewHome(t).recoveryHome },
	} {
		t.Run(part, func(t *testing.T) {
			h := home(t)
			run := func(screen atTheScreen, args ...string) result {
				self := h.table.Spawn()
				defer h.table.Kill(self)
				opts := h.options(self)
				screen.Containment = opts.userEngine.containment
				opts.userEngine.containment = screen
				return runCLIWithOpts(opts, args...)
			}
			const why, way = "this account is not signed in at the screen of the Mac", "through Screen Sharing"
			apply := []string{part, "apply", "--apply"}
			h.unchanged(t, func() {
				for _, preview := range [][]string{{part, "plan"}, {part, "apply"}} {
					p := run(atTheScreen{}, preview...)
					if p.err != nil {
						t.Error(p.err)
					}
					says(t, p.stdout, "blocked: "+why, way)
				}
				a := run(atTheScreen{}, apply...)
				if got := ExitCodeFor(a.err); got != contract.ExitRefused {
					t.Errorf("apply: exit %d (%v), want %d", got, a.err, contract.ExitRefused)
				}
				says(t, a.stderr, "wskit changed nothing", why, way)
			})
			// A preview in a sandbox gets no answer, and that is no reason to refuse.
			if p := run(atTheScreen{err: errors.New("no answer")}, part, "plan"); p.err != nil || strings.Contains(p.stdout, "blocked") {
				t.Errorf("the preview without an answer: %v\n%s", p.err, p.stdout)
			}
			if a := run(atTheScreen{in: true}, apply...); a.err != nil {
				t.Fatalf("signed in: %v\n%s", a.err, a.stderr)
			}
			if a := run(atTheScreen{}, apply...); a.err != nil {
				t.Errorf("the second apply: %v", a.err)
			}
		})
	}
}

// Without the service manager of the account mise cannot start. The part says so
// before it opens a run, and names the way.
func TestRuntimesNeedsTheServiceManager(t *testing.T) {
	h := newRuntimesHome(t)
	run := func(args ...string) result {
		self := h.table.Spawn()
		defer h.table.Kill(self)
		opts := h.options(self)
		opts.userEngine.containment = noManager{opts.userEngine.containment}
		return runCLIWithOpts(opts, args...)
	}
	const way = "sign in as this account"
	h.unchanged(t, func() {
		p := run("runtimes", "plan")
		if p.err != nil {
			t.Error(p.err)
		}
		says(t, p.stdout, "blocked: the service manager of this account does not run", way)
		a := run(applyRuntimes...)
		if got := ExitCodeFor(a.err); got != contract.ExitRefused {
			t.Errorf("apply: exit %d (%v), want %d", got, a.err, contract.ExitRefused)
		}
		says(t, a.stderr, "wskit changed nothing", way)
	})
	h.ok(t, applyRuntimes...) // signed in
	// Without a program to start, nothing is in the way.
	if p := run("runtimes", "plan"); p.err != nil || strings.Contains(p.stdout, "blocked") {
		t.Errorf("the plan after the apply: %v\n%s", p.err, p.stdout)
	}
	if a := run(applyRuntimes...); a.err != nil {
		t.Errorf("the second apply: %v", a.err)
	}
}
