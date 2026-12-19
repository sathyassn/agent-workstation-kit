package lockout_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/lockout"
	"github.com/sathyassn/agent-workstation-kit/internal/platform"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

// Host paths of the fixture root. Each is resolved under the test root.
const (
	sudoersPath = "/etc/sudoers"
	dropInDir   = "/etc/sudoers.d"
	dropInPath  = "/etc/sudoers.d/90-admin"
	sshdPath    = "/etc/ssh/sshd_config"
	passwdPath  = "/etc/passwd"
	shellsPath  = "/etc/shells"
	shadowPath  = "/etc/shadow"
	bashrcPath  = "/export/alice/.bashrc"
	journalDir  = "/var/lib/wskit/journal"
	recordPath  = "/var/lib/wskit/journal/record.json"
	visudoBin   = "/usr/sbin/visudo"
	sshdBin     = "/usr/sbin/sshd"
	admin       = "alice"
	blockID     = contract.BlockID("wskit-shell")
	blockBegin  = "# >>> wskit-shell >>>"
	blockEnd    = "# <<< wskit-shell <<<"
	cleanBashrc = "export EDITOR=vi\n" + blockBegin + "\nalias ll='ls -l'\n" + blockEnd + "\n"
	cleanUsers  = "root:x:0:0:root:/root:/bin/bash\nalice:x:1000:1000:Alice:/export/alice:/bin/bash\n"
	cleanShells = "# /etc/shells: valid login shells\n/bin/sh\n/bin/bash\n"
	cleanShadow = "root:*:19000:0:99999:7:::\nalice:hashed-password:19000:0:99999:7:::\n"
	// The clean sudoers has no @includedir: under a test root an include
	// cannot be confined, so it fails C1 (review High 1). The oracle reads
	// the drop-in folder itself.
	cleanSudoers = "Defaults env_reset\nroot ALL=(ALL:ALL) ALL\n# include lines are comments when # is followed by a space\n"
)

// fixedNow is the clock the console-login check sees: day 20000 after the
// epoch, so a shadow expiry day below 20000 has passed.
func fixedNow() time.Time { return time.Unix(20000*24*60*60+3600, 0).UTC() }

// fixture is a test root holding a host that passes every check.
type fixture struct {
	t    *testing.T
	root string
	// bad lists root-joined paths the fake visudo or sshd rejects.
	bad    map[string]bool
	runErr error
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: root, bad: map[string]bool{}}
	f.write(sudoersPath, cleanSudoers)
	f.write(dropInPath, "alice ALL=(ALL:ALL) ALL\n")
	f.write(sshdPath, "PermitRootLogin no\nPasswordAuthentication no\n")
	f.write(passwdPath, cleanUsers)
	f.write(shellsPath, cleanShells)
	f.write(shadowPath, cleanShadow)
	f.write(bashrcPath, cleanBashrc)
	f.writeRecord(engine.Record{Version: 2, Op: engine.OpApply, Status: engine.StatusIdle, RunID: "run-1", Unit: contract.UnitShell, Scope: contract.ScopeUser})
	return f
}

func (f *fixture) abs(hostPath string) string { return filepath.Join(f.root, hostPath) }

func (f *fixture) write(hostPath, content string) {
	f.t.Helper()
	p := f.abs(hostPath)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) remove(hostPath string) {
	f.t.Helper()
	if err := os.RemoveAll(f.abs(hostPath)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) writeRecord(r engine.Record) {
	f.t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write(recordPath, string(data)+"\n")
}

// unreadable makes hostPath unreadable to this process and restores it at
// cleanup so the test root can be removed.
func (f *fixture) unreadable(hostPath string) {
	f.t.Helper()
	if os.Geteuid() == 0 {
		f.t.Skip("root reads any file; the needs-root path cannot be shown as root")
	}
	p := f.abs(hostPath)
	info, err := os.Stat(p)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, 0); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = os.Chmod(p, info.Mode().Perm()) })
}

func (f *fixture) runner() *platformtest.Runner {
	return platformtest.NewRunner(func(argv []string) (platform.ExecResult, error) {
		if f.runErr != nil {
			return platform.ExecResult{}, f.runErr
		}
		if f.bad[argv[len(argv)-1]] {
			// A parse error that quotes the offending line, as visudo does.
			return platform.ExecResult{ExitCode: 1, Stdout: validatorQuote, Stderr: "syntax error near line 2: " + validatorQuote}, nil
		}
		return platform.ExecResult{}, nil
	})
}

func (f *fixture) input(r platform.CommandRunner) lockout.Input {
	return lockout.Input{
		Root:       f.root,
		Admin:      admin,
		JournalDir: journalDir,
		Blocks:     []lockout.Block{{Path: bashrcPath, ID: blockID, Begin: blockBegin, End: blockEnd, Unit: contract.UnitShell}},
		Runner:     r,
		Visudo:     visudoBin,
		SSHD:       sshdBin,
		Now:        fixedNow,
	}
}

func (f *fixture) check() (lockout.Report, *platformtest.Runner) {
	f.t.Helper()
	r := f.runner()
	rep, err := lockout.Check(context.Background(), f.input(r))
	if err != nil {
		f.t.Fatalf("Check: %v", err)
	}
	return rep, r
}

// only returns the findings of one check.
func only(rep lockout.Report, c lockout.CheckID) []lockout.Finding {
	var out []lockout.Finding
	for _, fd := range rep.Findings {
		if fd.Check == c {
			out = append(out, fd)
		}
	}
	return out
}

// wantOne asserts that check c reports exactly one finding that is not a
// pass, at path, with status and owning unit.
func wantOne(t *testing.T, rep lockout.Report, c lockout.CheckID, path string, status lockout.Status, unit lockout.Owner) {
	t.Helper()
	var hits []lockout.Finding
	for _, fd := range only(rep, c) {
		if fd.Status != lockout.StatusPass {
			hits = append(hits, fd)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("%s: %d problem findings, want 1: %+v", c, len(hits), rep.Findings)
	}
	fd := hits[0]
	if fd.Path != path || fd.Status != status || fd.Unit != unit {
		t.Fatalf("%s finding = %+v, want path %q, status %q, unit %q", c, fd, path, status, unit)
	}
	if fd.Detail == "" {
		t.Fatalf("%s finding has no detail: %+v", c, fd)
	}
	if rep.Clean() {
		t.Fatalf("report with a %s problem reports clean", c)
	}
}

// TestCleanRoot is the clean-root half of AC-1 and AC-4: every check runs
// and passes, and the report is clean.
func TestCleanRoot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rep, _ := f.check()
	if !rep.Clean() {
		t.Fatalf("clean root not clean: %+v", rep.Findings)
	}
	if len(rep.Problems()) != 0 {
		t.Fatalf("Problems() = %+v, want none", rep.Problems())
	}
	for _, c := range []lockout.CheckID{lockout.CheckSudoers, lockout.CheckSSHD, lockout.CheckConsoleLogin, lockout.CheckManagedBlock, lockout.CheckEngineRecord} {
		got := only(rep, c)
		if len(got) == 0 {
			t.Fatalf("no %s finding on a clean root", c)
		}
		for _, fd := range got {
			if fd.Status != lockout.StatusPass {
				t.Fatalf("%s: %+v, want pass", c, fd)
			}
		}
	}
	if got := len(only(rep, lockout.CheckSudoers)); got != 2 {
		t.Fatalf("sudoers findings = %d, want 2 (main file and one drop-in)", got)
	}
}

// TestEmptyReportIsNotClean: a report with no findings proves nothing.
func TestEmptyReportIsNotClean(t *testing.T) {
	t.Parallel()
	if (lockout.Report{}).Clean() {
		t.Fatal("empty report reports clean")
	}
}

// TestSudoers covers C1 (AC-1, AC-3): a main file or a drop-in that fails
// visudo -c names the accounts unit.
func TestSudoers(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(f *fixture)
		path  string
	}{
		{"main file fails visudo", func(f *fixture) { f.bad[f.abs(sudoersPath)] = true }, sudoersPath},
		{"drop-in fails visudo", func(f *fixture) { f.bad[f.abs(dropInPath)] = true }, dropInPath},
		{"main file missing", func(f *fixture) { f.remove(sudoersPath) }, sudoersPath},
		{"drop-in is a link", func(f *fixture) {
			if err := os.Symlink(f.abs(sudoersPath), f.abs("/etc/sudoers.d/91-link")); err != nil {
				t.Fatal(err)
			}
		}, "/etc/sudoers.d/91-link"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setup(f)
			rep, _ := f.check()
			wantOne(t, rep, lockout.CheckSudoers, tc.path, lockout.StatusFail, lockout.OwnerAccounts)
		})
	}
}

// TestSudoersSkipsIgnoredDropIns: sudo skips drop-in names that end in "~"
// or hold a ".", so the oracle does not judge them either.
func TestSudoersSkipsIgnoredDropIns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.write("/etc/sudoers.d/README~", "not sudoers\n")
	f.write("/etc/sudoers.d/90-admin.dpkg-old", "not sudoers\n")
	f.bad[f.abs("/etc/sudoers.d/README~")] = true
	f.bad[f.abs("/etc/sudoers.d/90-admin.dpkg-old")] = true
	rep, r := f.check()
	if !rep.Clean() {
		t.Fatalf("ignored drop-ins judged: %+v", rep.Findings)
	}
	for _, call := range r.Calls() {
		if strings.Contains(call[len(call)-1], "README") || strings.Contains(call[len(call)-1], "dpkg-old") {
			t.Fatalf("ran %v on an ignored drop-in", call)
		}
	}
}

// TestSudoersDropInCap (review Low 2): the oracle reads at most MaxDropIns
// drop-in entries; past that the check fails and runs no drop-in.
func TestSudoersDropInCap(t *testing.T) {
	t.Parallel()
	for _, n := range []int{lockout.MaxDropIns, lockout.MaxDropIns + 1} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.remove(dropInPath)
			for i := range n {
				f.write(dropInDir+"/admin-"+strconv.Itoa(i), "alice ALL=(ALL:ALL) ALL\n")
			}
			rep, r := f.check()
			if n == lockout.MaxDropIns {
				if !rep.Clean() || len(r.Calls()) != n+2 {
					t.Fatalf("%d drop-ins: %d calls, problems %+v", n, len(r.Calls()), rep.Problems())
				}
				return
			}
			wantOne(t, rep, lockout.CheckSudoers, dropInDir, lockout.StatusFail, lockout.OwnerAccounts)
			for _, call := range r.Calls() {
				if strings.HasPrefix(call[len(call)-1], f.abs(dropInDir)) {
					t.Fatalf("ran %v past the cap", call)
				}
			}
		})
	}
}

// TestSudoersMissingDropInFolder: no drop-in folder is not a problem.
func TestSudoersMissingDropInFolder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.remove(dropInDir)
	rep, _ := f.check()
	if !rep.Clean() {
		t.Fatalf("missing drop-in folder: %+v", rep.Findings)
	}
}

// TestSSHD covers C2 (AC-1, AC-3).
func TestSSHD(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(f *fixture)
	}{
		{"config fails sshd -t", func(f *fixture) { f.bad[f.abs(sshdPath)] = true }},
		{"config missing", func(f *fixture) { f.remove(sshdPath) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setup(f)
			rep, _ := f.check()
			wantOne(t, rep, lockout.CheckSSHD, sshdPath, lockout.StatusFail, lockout.OwnerSSH)
		})
	}
}

// validatorQuote is a file line a validator might quote in its output.
const validatorQuote = "alice:hashed-password:19000:0:99999:7:::\n"

// TestValidatorDetailHasNoOutput (review Medium 2): a validator finding
// carries only the program name and the exit code, never the validator's
// output, which can quote the file it read.
func TestValidatorDetailHasNoOutput(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bad[f.abs(sudoersPath)] = true
	f.bad[f.abs(sshdPath)] = true
	rep, _ := f.check()
	want := map[string]string{sudoersPath: "visudo exited 1", sshdPath: "sshd exited 1"}
	for _, fd := range rep.Problems() {
		if w, ok := want[fd.Path]; !ok || fd.Detail != w {
			t.Fatalf("finding %+v, want detail %q", fd, w)
		}
		delete(want, fd.Path)
	}
	if len(want) != 0 {
		t.Fatalf("missing findings for %v", want)
	}
}

// TestRunnerFailureIsNotPass: a validator that cannot start judges nothing.
// With no drop-ins, each of C1 and C2 must report exactly one failure, so
// the test also fails if a check reports nothing (review Low 1).
func TestRunnerFailureIsNotPass(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.remove(dropInDir)
	f.runErr = errors.New("start /usr/sbin/visudo: no such file")
	rep, _ := f.check()
	wantOne(t, rep, lockout.CheckSudoers, sudoersPath, lockout.StatusFail, lockout.OwnerAccounts)
	wantOne(t, rep, lockout.CheckSSHD, sshdPath, lockout.StatusFail, lockout.OwnerSSH)
	for _, c := range []lockout.CheckID{lockout.CheckSudoers, lockout.CheckSSHD} {
		if got := len(only(rep, c)); got != 1 {
			t.Fatalf("%s: %d findings, want 1", c, got)
		}
	}
}

// ctxRunner records each validator run's deadline and working folder. With
// hang set, it waits for its context to end, as a validator stuck on a FIFO
// include would.
type ctxRunner struct {
	mu    sync.Mutex
	hang  bool
	left  []time.Duration
	dirs  []string
	calls [][]string
}

func (r *ctxRunner) Run(ctx context.Context, spec platform.ExecSpec) (platform.ExecResult, error) {
	r.mu.Lock()
	left := time.Duration(-1)
	if dl, ok := ctx.Deadline(); ok {
		left = time.Until(dl)
	}
	r.left = append(r.left, left)
	r.dirs = append(r.dirs, spec.Dir)
	r.calls = append(r.calls, spec.Argv)
	r.mu.Unlock()
	if r.hang {
		<-ctx.Done()
		return platform.ExecResult{}, ctx.Err()
	}
	return platform.ExecResult{}, nil
}

// TestValidatorDeadlineAndFolder (review High 1): every validator run has a
// deadline no longer than the fixed timeout, and runs in the resolved root.
func TestValidatorDeadlineAndFolder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := &ctxRunner{}
	rep, err := lockout.Check(context.Background(), f.input(r))
	if err != nil || !rep.Clean() {
		t.Fatalf("Check = %+v, %v; want clean", rep.Problems(), err)
	}
	root, err := filepath.EvalSymlinks(f.root)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 3 {
		t.Fatalf("calls = %v, want 3", r.calls)
	}
	for i := range r.calls {
		if r.left[i] <= 0 || r.left[i] > lockout.ValidatorTimeout {
			t.Fatalf("call %v has %v left, want a deadline within %v", r.calls[i], r.left[i], lockout.ValidatorTimeout)
		}
		if r.dirs[i] != root {
			t.Fatalf("call %v runs in %q, want the resolved root %q", r.calls[i], r.dirs[i], root)
		}
	}
}

// TestValidatorTimeout (review High 1): a validator that never finishes is
// stopped at the timeout and reported as a failure, not an error.
func TestValidatorTimeout(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rep, err := lockout.CheckWithTimeout(context.Background(), f.input(&ctxRunner{hang: true}), 20*time.Millisecond)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	for _, c := range []lockout.CheckID{lockout.CheckSudoers, lockout.CheckSSHD} {
		got := only(rep, c)
		if len(got) == 0 {
			t.Fatalf("no %s finding", c)
		}
		for _, fd := range got {
			if fd.Status != lockout.StatusFail || !strings.Contains(fd.Detail, "did not finish") {
				t.Fatalf("%s finding %+v, want a timeout failure", c, fd)
			}
		}
	}
}

// TestValidatorIncludeRefused (review High 1): under a test root, a file
// with an include directive fails and is not handed to its validator,
// since the validator would resolve the include on the host.
func TestValidatorIncludeRefused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		path    string
		content string
		check   lockout.CheckID
		unit    lockout.Owner
	}{
		{"sudoers #include", sudoersPath, cleanSudoers + "#include /etc/sudoers.custom\n", lockout.CheckSudoers, lockout.OwnerAccounts},
		{"sudoers @include", sudoersPath, cleanSudoers + "@include /etc/sudoers.custom\n", lockout.CheckSudoers, lockout.OwnerAccounts},
		{"sudoers #includedir", sudoersPath, cleanSudoers + "#includedir /etc/sudoers.d\n", lockout.CheckSudoers, lockout.OwnerAccounts},
		{"sudoers @includedir", sudoersPath, cleanSudoers + "@includedir /etc/sudoers.d\n", lockout.CheckSudoers, lockout.OwnerAccounts},
		{"drop-in @include", dropInPath, "  @include /etc/shadow\n", lockout.CheckSudoers, lockout.OwnerAccounts},
		{"sshd Include", sshdPath, "Include /etc/ssh/sshd_config.d/*.conf\nPermitRootLogin no\n", lockout.CheckSSHD, lockout.OwnerSSH},
		{"sshd include=", sshdPath, "PermitRootLogin no\n\tinclude=/etc/ssh/extra.conf\n", lockout.CheckSSHD, lockout.OwnerSSH},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.write(tc.path, tc.content)
			rep, r := f.check()
			wantOne(t, rep, tc.check, tc.path, lockout.StatusFail, tc.unit)
			for _, fd := range rep.Problems() {
				if !strings.Contains(fd.Detail, "include") {
					t.Fatalf("detail %q does not name the include", fd.Detail)
				}
			}
			for _, call := range r.Calls() {
				if call[len(call)-1] == f.abs(tc.path) {
					t.Fatalf("ran %v on a file with an include", call)
				}
			}
		})
	}
}

// TestValidatorIncludeComment: a comment that only mentions include is not
// a directive.
func TestValidatorIncludeComment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.write(sshdPath, "# Include /etc/ssh/sshd_config.d/*.conf\nPermitRootLogin no\n")
	rep, _ := f.check()
	if !rep.Clean() {
		t.Fatalf("comments judged as includes: %+v", rep.Problems())
	}
}

// TestConsoleLogin covers C3 (AC-1, AC-3): the admin account is missing,
// locked, expired, or has a shell that is not a login shell.
func TestConsoleLogin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(f *fixture)
		path  string
	}{
		{"account missing", func(f *fixture) {
			f.write(passwdPath, "root:x:0:0:root:/root:/bin/bash\n")
		}, passwdPath},
		{"password locked", func(f *fixture) {
			f.write(shadowPath, "alice:!hashed-password:19000:0:99999:7:::\n")
		}, shadowPath},
		{"no password set", func(f *fixture) {
			f.write(shadowPath, "alice:*:19000:0:99999:7:::\n")
		}, shadowPath},
		{"account expired", func(f *fixture) {
			f.write(shadowPath, "alice:hashed-password:19000:0:99999:7::19999:\n")
		}, shadowPath},
		// pam_unix (passverify.c, curdays >= sp_expire) and shadow
		// (isexpired.c, now >= sp_expire) refuse a login on the expiry day.
		{"account expires today", func(f *fixture) {
			f.write(shadowPath, "alice:hashed-password:19000:0:99999:7::20000:\n")
		}, shadowPath},
		// Review High 2: default pam_unix refuses an empty password.
		{"empty password", func(f *fixture) {
			f.write(shadowPath, "alice::19000:0:99999:7:::\n")
		}, shadowPath},
		// Review High 2: last change 19000 + maximum 900 + inactive 100 is
		// day 20000, today, so the password aged out and the account is off.
		{"inactive period elapsed", func(f *fixture) {
			f.write(shadowPath, "alice:hashed-password:19000:0:900:7:100::\n")
		}, shadowPath},
		{"no shadow entry", func(f *fixture) {
			f.write(shadowPath, "root:*:19000:0:99999:7:::\n")
		}, shadowPath},
		{"shell not in /etc/shells", func(f *fixture) {
			f.write(passwdPath, "alice:x:1000:1000:Alice:/export/alice:/usr/bin/zsh\n")
		}, passwdPath},
		{"nologin shell", func(f *fixture) {
			f.write(passwdPath, "alice:x:1000:1000:Alice:/export/alice:/usr/sbin/nologin\n")
			f.write(shellsPath, cleanShells+"/usr/sbin/nologin\n")
		}, passwdPath},
		{"shells file missing", func(f *fixture) { f.remove(shellsPath) }, shellsPath},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setup(f)
			rep, _ := f.check()
			wantOne(t, rep, lockout.CheckConsoleLogin, tc.path, lockout.StatusFail, lockout.OwnerAccounts)
		})
	}
}

// TestConsoleLoginStillAllowed: shadow entries that still allow a login
// pass.
func TestConsoleLoginStillAllowed(t *testing.T) {
	t.Parallel()
	for name, shadow := range map[string]string{
		"expiry ahead":   "alice:hashed-password:19000:0:99999:7::20001:\n",
		"inactive ahead": "alice:hashed-password:19000:0:900:7:101::\n",
		// Day 0 means "change the password at next login": not a lockout.
		"change at next login": "alice:hashed-password:0:0:19000:7:100::\n",
		"aging off":            "alice:hashed-password:19000:0::7:100::\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.write(shadowPath, shadow)
			rep, _ := f.check()
			if !rep.Clean() {
				t.Fatalf("%s: %+v", name, rep.Problems())
			}
		})
	}
}

// TestManagedBlocks covers C4 (AC-1, AC-3): the finding names the unit the
// caller gave with the block.
func TestManagedBlocks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
	}{
		{"unterminated", "export EDITOR=vi\n" + blockBegin + "\nalias ll='ls -l'\n"},
		{"lone end marker", "export EDITOR=vi\n" + blockEnd + "\n"},
		{"duplicated", cleanBashrc + cleanBashrc},
		{"end before begin", blockEnd + "\nalias ll='ls -l'\n" + blockBegin + "\n"},
		{"two begin lines", blockBegin + "\n" + blockBegin + "\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.write(bashrcPath, tc.content)
			rep, _ := f.check()
			wantOne(t, rep, lockout.CheckManagedBlock, bashrcPath, lockout.StatusFail, lockout.Owner(contract.UnitShell))
		})
	}
}

// TestManagedBlockAbsentIsPass: a file with no marker, or no file at all,
// holds no half-written block.
func TestManagedBlockAbsentIsPass(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(f *fixture){
		"no marker": func(f *fixture) { f.write(bashrcPath, "export EDITOR=vi\n") },
		"no file":   func(f *fixture) { f.remove(bashrcPath) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			setup(f)
			rep, _ := f.check()
			if !rep.Clean() {
				t.Fatalf("%s: %+v", name, rep.Findings)
			}
		})
	}
}

// TestManagedBlockNeedsMarkerText (review Medium 1): with only an ID, two
// Begin lines or End before Begin would pass, so a block without its Begin
// and End markers is refused.
func TestManagedBlockNeedsMarkerText(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.write(bashrcPath, blockEnd+"\n"+blockBegin+"\n")
	for name, b := range map[string]lockout.Block{
		"no markers":   {Path: bashrcPath, ID: blockID, Unit: contract.UnitShell},
		"no begin":     {Path: bashrcPath, ID: blockID, End: blockEnd, Unit: contract.UnitShell},
		"no end":       {Path: bashrcPath, ID: blockID, Begin: blockBegin, Unit: contract.UnitShell},
		"same markers": {Path: bashrcPath, ID: blockID, Begin: blockBegin, End: blockBegin, Unit: contract.UnitShell},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := f.input(f.runner())
			in.Blocks = []lockout.Block{b}
			rep, err := lockout.Check(context.Background(), in)
			if !errors.Is(err, lockout.ErrInput) {
				t.Fatalf("Check = %+v, %v; want ErrInput", rep.Findings, err)
			}
		})
	}
}

// TestManagedBlockLinkNotFollowed: a link is reported, never read through.
func TestManagedBlockLinkNotFollowed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.write("/export/alice/real-bashrc", cleanBashrc)
	f.remove(bashrcPath)
	if err := os.Symlink(f.abs("/export/alice/real-bashrc"), f.abs(bashrcPath)); err != nil {
		t.Fatal(err)
	}
	rep, _ := f.check()
	wantOne(t, rep, lockout.CheckManagedBlock, bashrcPath, lockout.StatusFail, lockout.Owner(contract.UnitShell))
}

// TestManagedBlockOddFiles (review Low 3): a FIFO is reported without
// blocking, and a file over MaxRead is reported without being judged.
func TestManagedBlockOddFiles(t *testing.T) {
	t.Parallel()
	tests := map[string]func(f *fixture){
		"fifo": func(f *fixture) {
			f.remove(bashrcPath)
			if err := syscall.Mkfifo(f.abs(bashrcPath), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"over the read cap": func(f *fixture) {
			f.write(bashrcPath, cleanBashrc+strings.Repeat("#", lockout.MaxRead))
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			setup(f)
			rep, _ := f.check()
			wantOne(t, rep, lockout.CheckManagedBlock, bashrcPath, lockout.StatusFail, lockout.Owner(contract.UnitShell))
		})
	}
}

// TestEngineRecord covers C5 (AC-1, AC-3).
func TestEngineRecord(t *testing.T) {
	t.Parallel()
	claim := &engine.Claim{RunID: "run-1", Claimant: platform.ProcessIdentity{BootID: "boot-a", PID: 4242, StartTime: "t1"}, Expires: fixedNow()}
	rec := func(s engine.Status, c *engine.Claim) engine.Record {
		return engine.Record{Version: 2, Op: engine.OpApply, Status: s, RunID: "run-1", Unit: contract.UnitShell, Scope: contract.ScopeUser, Claim: c}
	}
	tests := []struct {
		name  string
		setup func(f *fixture)
	}{
		{"applying, unclaimed", func(f *fixture) { f.writeRecord(rec(engine.StatusApplying, nil)) }},
		{"restoring, claimed", func(f *fixture) { f.writeRecord(rec(engine.StatusRestoring, claim)) }},
		{"restored, reapply due", func(f *fixture) { f.writeRecord(rec(engine.StatusRestored, nil)) }},
		{"idle with a leftover claim", func(f *fixture) { f.writeRecord(rec(engine.StatusIdle, claim)) }},
		{"unknown status", func(f *fixture) { f.writeRecord(rec(engine.Status("paused"), nil)) }},
		{"not JSON", func(f *fixture) { f.write(recordPath, "{\"status\":") }},
		{"unknown field", func(f *fixture) {
			f.write(recordPath, `{"version":2,"op":"apply","status":"idle","run_id":"run-1","surprise":true}`+"\n")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setup(f)
			rep, _ := f.check()
			wantOne(t, rep, lockout.CheckEngineRecord, recordPath, lockout.StatusFail, lockout.OwnerEngine)
		})
	}
}

// TestEngineRecordMissingIsPass: no record means no run ever started here.
func TestEngineRecordMissingIsPass(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.remove(recordPath)
	rep, _ := f.check()
	if !rep.Clean() {
		t.Fatalf("missing record: %+v", rep.Findings)
	}
}

// TestNoJournalIsRefused (review High 3): without a journal folder C5
// cannot run, so Check refuses the input instead of returning a report that
// could be clean while a run is half-done.
func TestNoJournalIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.writeRecord(engine.Record{Version: 2, Op: engine.OpApply, Status: engine.StatusApplying, RunID: "run-1", Unit: contract.UnitShell, Scope: contract.ScopeUser})
	in := f.input(f.runner())
	in.JournalDir = ""
	rep, err := lockout.Check(context.Background(), in)
	if !errors.Is(err, lockout.ErrInput) {
		t.Fatalf("Check = %+v, %v; want ErrInput", rep.Findings, err)
	}
	if rep.Clean() {
		t.Fatal("refused input gave a clean report")
	}
}

// entry is one file or folder of a snapshot.
type entry struct {
	mode fs.FileMode
	sum  string
}

func snapshot(t *testing.T, root string) map[string]entry {
	t.Helper()
	out := map[string]entry{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		e := entry{mode: info.Mode()}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			e.sum = "link:" + target
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p) // #nosec G304 G122 -- a path inside the root this test built
			if err != nil {
				return err
			}
			h := sha256.Sum256(data)
			e.sum = hex.EncodeToString(h[:])
		}
		out[p] = e
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestReadOnly covers AC-2: Check leaves every file, folder and mode of the
// root as it found them, and runs only visudo -c and sshd -t.
func TestReadOnly(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// One problem per check, so every read path runs.
	f.bad[f.abs(dropInPath)] = true
	f.bad[f.abs(sshdPath)] = true
	f.write(shadowPath, "alice:!hashed-password:19000:0:99999:7:::\n")
	f.write(bashrcPath, blockBegin+"\n")
	f.writeRecord(engine.Record{Version: 2, Op: engine.OpApply, Status: engine.StatusApplying, RunID: "run-1", Unit: contract.UnitShell, Scope: contract.ScopeUser})
	if err := os.Chmod(f.abs(sudoersPath), 0o400); err != nil {
		t.Fatal(err)
	}

	before := snapshot(t, f.root)
	_, r := f.check()
	after := snapshot(t, f.root)

	if len(before) != len(after) {
		t.Fatalf("entries changed: %d before, %d after", len(before), len(after))
	}
	for p, b := range before {
		if a, ok := after[p]; !ok || a != b {
			t.Fatalf("%s changed: before %+v, after %+v", p, b, after[p])
		}
	}

	want := [][]string{
		{visudoBin, "-c", "-f", f.abs(sudoersPath)},
		{visudoBin, "-c", "-f", f.abs(dropInPath)},
		{sshdBin, "-t", "-f", f.abs(sshdPath)},
	}
	calls := r.Calls()
	if len(calls) != len(want) {
		t.Fatalf("runner calls = %v, want %v", calls, want)
	}
	for i := range want {
		if !slices.Equal(calls[i], want[i]) {
			t.Fatalf("runner call %d = %v, want %v", i, calls[i], want[i])
		}
	}
}

// TestNeedsRoot covers AC-5: a root-only file this process cannot open is
// reported as needs-root, never pass, and is not handed to a validator.
func TestNeedsRoot(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		hidden string
		check  lockout.CheckID
		path   string
		unit   lockout.Owner
	}{
		{"sudoers", sudoersPath, lockout.CheckSudoers, sudoersPath, lockout.OwnerAccounts},
		{"drop-in folder", dropInDir, lockout.CheckSudoers, dropInDir, lockout.OwnerAccounts},
		{"drop-in file", dropInPath, lockout.CheckSudoers, dropInPath, lockout.OwnerAccounts},
		{"sshd config", sshdPath, lockout.CheckSSHD, sshdPath, lockout.OwnerSSH},
		{"shadow", shadowPath, lockout.CheckConsoleLogin, shadowPath, lockout.OwnerAccounts},
		{"managed block file", bashrcPath, lockout.CheckManagedBlock, bashrcPath, lockout.Owner(contract.UnitShell)},
		{"engine record", recordPath, lockout.CheckEngineRecord, recordPath, lockout.OwnerEngine},
		{"journal folder", journalDir, lockout.CheckEngineRecord, recordPath, lockout.OwnerEngine},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.unreadable(tc.hidden)
			rep, r := f.check()
			wantOne(t, rep, tc.check, tc.path, lockout.StatusNeedsRoot, tc.unit)
			for _, fd := range only(rep, tc.check) {
				if fd.Path == tc.path && fd.Status == lockout.StatusPass {
					t.Fatalf("unreadable %s passed: %+v", tc.path, fd)
				}
			}
			for _, call := range r.Calls() {
				if call[len(call)-1] == f.abs(tc.hidden) {
					t.Fatalf("handed unreadable %s to %v", tc.hidden, call)
				}
			}
		})
	}
}

// TestJourney covers AC-4: one root holding one condition per check names
// each one with its owning unit; the same root, repaired, reports clean.
func TestJourney(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.bad[f.abs(dropInPath)] = true
	f.bad[f.abs(sshdPath)] = true
	f.write(passwdPath, "alice:x:1000:1000:Alice:/export/alice:/usr/sbin/nologin\n")
	f.write(bashrcPath, cleanBashrc+blockBegin+"\n")
	f.writeRecord(engine.Record{Version: 2, Op: engine.OpApply, Status: engine.StatusApplying, RunID: "run-1", Unit: contract.UnitShell, Scope: contract.ScopeUser})

	rep, _ := f.check()
	want := map[lockout.CheckID]lockout.Finding{
		lockout.CheckSudoers:      {Check: lockout.CheckSudoers, Unit: lockout.OwnerAccounts, Path: dropInPath, Status: lockout.StatusFail},
		lockout.CheckSSHD:         {Check: lockout.CheckSSHD, Unit: lockout.OwnerSSH, Path: sshdPath, Status: lockout.StatusFail},
		lockout.CheckConsoleLogin: {Check: lockout.CheckConsoleLogin, Unit: lockout.OwnerAccounts, Path: passwdPath, Status: lockout.StatusFail},
		lockout.CheckManagedBlock: {Check: lockout.CheckManagedBlock, Unit: lockout.Owner(contract.UnitShell), Path: bashrcPath, Status: lockout.StatusFail},
		lockout.CheckEngineRecord: {Check: lockout.CheckEngineRecord, Unit: lockout.OwnerEngine, Path: recordPath, Status: lockout.StatusFail},
	}
	problems := rep.Problems()
	if len(problems) != len(want) {
		t.Fatalf("problems = %+v, want one per check", problems)
	}
	for _, p := range problems {
		w, ok := want[p.Check]
		if !ok {
			t.Fatalf("unexpected problem %+v", p)
		}
		p.Detail = ""
		if p != w {
			t.Fatalf("problem = %+v, want %+v", p, w)
		}
		delete(want, p.Check)
	}
	if rep.Clean() {
		t.Fatal("root with five problems reports clean")
	}

	// Repair the root: the same call now reports clean.
	delete(f.bad, f.abs(dropInPath))
	delete(f.bad, f.abs(sshdPath))
	f.write(passwdPath, cleanUsers)
	f.write(bashrcPath, cleanBashrc)
	f.writeRecord(engine.Record{Version: 2, Op: engine.OpApply, Status: engine.StatusIdle, RunID: "run-1", Unit: contract.UnitShell, Scope: contract.ScopeUser})
	rep, _ = f.check()
	if !rep.Clean() {
		t.Fatalf("repaired root not clean: %+v", rep.Problems())
	}
}

// TestInput refuses input Check cannot judge.
func TestInput(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	r := f.runner()
	tests := map[string]func(in *lockout.Input){
		"relative root":          func(in *lockout.Input) { in.Root = "relative/root" },
		"no admin":               func(in *lockout.Input) { in.Admin = "" },
		"admin with a colon":     func(in *lockout.Input) { in.Admin = "alice:x" },
		"no runner":              func(in *lockout.Input) { in.Runner = nil },
		"relative journal":       func(in *lockout.Input) { in.JournalDir = "var/lib/wskit" },
		"relative block path":    func(in *lockout.Input) { in.Blocks[0].Path = "export/alice/.bashrc" },
		"block path with ..":     func(in *lockout.Input) { in.Blocks[0].Path = "/export/alice/../../etc/shadow" },
		"journal with ..":        func(in *lockout.Input) { in.JournalDir = "/var/lib/../../etc" },
		"block without ID":       func(in *lockout.Input) { in.Blocks[0].ID = "" },
		"block without unit":     func(in *lockout.Input) { in.Blocks[0].Unit = "" },
		"relative visudo binary": func(in *lockout.Input) { in.Visudo = "visudo" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := f.input(r)
			mutate(&in)
			if _, err := lockout.Check(context.Background(), in); !errors.Is(err, lockout.ErrInput) {
				t.Fatalf("Check = %v, want ErrInput", err)
			}
		})
	}
}

// TestCancelled stops before running a validator once ctx has ended.
func TestCancelled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := f.runner()
	if _, err := lockout.Check(ctx, f.input(r)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Check = %v, want context.Canceled", err)
	}
	if len(r.Calls()) != 0 {
		t.Fatalf("ran %v after cancel", r.Calls())
	}
}
