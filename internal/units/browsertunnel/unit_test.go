package browsertunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/engine/enginetest"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	lab         = "lab"
	labName     = "lab.example"
	updatedName = "updated.example"
)

func TestClientHostLifecycle(t *testing.T) {
	home, e, journal := setupEngine(t)
	initial := fixture(t, "ssh-config")
	ssh := filepath.Join(home, ".ssh")
	must(t, os.Mkdir(ssh, 0o700))
	conf := filepath.Join(ssh, "config")
	write(t, conf, initial)
	u := newUnit(t, Options{Home: home, HostChanges: []HostChange{
		{Action: HostSet, Alias: "lab-backup", HostName: "backup.example"},
		{Action: HostSet, Alias: lab, HostName: labName},
	}})
	p := plan(t, e, u)
	assertFile(t, conf, initial)
	assertMissing(t, u.hostFile)
	run(t, e, u, p)
	first := lastReceipt(t, journal)
	assertFile(t, u.hostFile, fixture(t, "managed-hosts"))
	const header = "# BEGIN wskit browser-tunnel include\n" +
		"Include ~/.ssh/config.d/agent-workstations\n" +
		"# END wskit browser-tunnel include\n"
	assertFile(t, conf, append([]byte(header), initial...))
	checkSSH(t, u, labName, "serveraliveinterval 19")

	repeat := plan(t, e, u)
	for _, ch := range repeat.Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("repeat plan has change %+v", ch)
		}
	}
	run(t, e, u, repeat)
	status, err := u.Status(t.Context())
	must(t, err)
	if !status.Applied || len(status.Drift) != 0 {
		t.Fatalf("after repeat apply: %+v", status)
	}

	update := newUnit(t, Options{Home: home, HostChanges: []HostChange{{Action: HostUpdate, Alias: lab, HostName: updatedName}}})
	run(t, e, update, plan(t, e, update))
	second := lastReceipt(t, journal)
	// A file replacement can also record the loss of a protected attribute.
	second.Changes = append(second.Changes, contract.AppliedChange{
		Change: contract.Change{Target: u.hostFile + "#xattr:com.apple.macl", Action: contract.ActionRemove, Risk: contract.RiskMedium},
		Backup: contract.BackupRef(string(second.RunID) + ":" + u.hostFile),
	})
	checkSSH(t, update, updatedName, "serveraliveinterval 19")
	undo(t, e, update, second)
	assertFile(t, u.hostFile, fixture(t, "managed-hosts"))
	checkSSH(t, u, labName)

	remove := newUnit(t, Options{Home: home, HostChanges: []HostChange{
		{Action: HostRemove, Alias: lab},
		{Action: HostRemove, Alias: "lab-backup"},
	}})
	run(t, e, remove, plan(t, e, remove))
	third := lastReceipt(t, journal)
	assertMissing(t, u.hostFile)
	assertFile(t, conf, initial)
	foreign := []byte("# Foreign edit made after apply.\r\n")
	write(t, conf, append(slices.Clone(initial), foreign...))
	undo(t, e, remove, third)
	want := append(append([]byte(header), initial...), foreign...)
	assertFile(t, conf, want)
	checkSSH(t, u, labName, "serveraliveinterval 19")
	undo(t, e, u, first)
	assertMissing(t, u.hostFile)
	assertFile(t, conf, append(slices.Clone(initial), foreign...))
}

// OpenSSH resolves ~ against the account database, so retarget just the home
// prefix in a temporary copy. The parsed stanza and its order are unchanged.
func checkSSH(t *testing.T, u *Unit, want string, options ...string) {
	t.Helper()
	if runtime.GOOS != linuxOS && runtime.GOOS != darwinOS {
		t.Skip("OpenSSH client test runs on Linux and macOS")
	}
	data, err := os.ReadFile(u.sshConfig)
	must(t, err)
	data = bytes.Replace(data, []byte("~/.ssh/config.d/agent-workstations"), []byte(u.hostFile), 1)
	conf := filepath.Join(t.TempDir(), "ssh-config")
	write(t, conf, data)
	// #nosec G204 -- the SSH process only parses a test-owned configuration.
	out, err := exec.CommandContext(t.Context(), "/usr/bin/ssh", "-G", "-F", conf, "--", lab).Output()
	must(t, err)
	lines := strings.Split(string(out), "\n")
	for _, want := range append(options, "hostname "+want) {
		if !slices.Contains(lines, want) {
			t.Fatalf("OpenSSH did not resolve %q", want)
		}
	}
}

func TestLinuxHookPreservesForeignBytes(t *testing.T) {
	home, e, journal := setupEngine(t)
	u := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookEnable})
	initial := bytes.Replace(fixture(t, "zshenv"), []byte("\n"), []byte("\r\n"), 1)
	write(t, u.zshenv, initial)
	// #nosec G302 -- use a different mode on this test fixture to check preservation.
	must(t, os.Chmod(u.zshenv, 0o640))
	p := plan(t, e, u)
	assertFile(t, u.zshenv, initial)
	run(t, e, u, p)
	enableReceipt := lastReceipt(t, journal)
	got, err := os.ReadFile(u.zshenv)
	must(t, err)
	want := append(slices.Clone(initial), []byte("\n# BEGIN wskit browser-tunnel hook (added newline)\n"+
		"if [[ -n ${SSH_CONNECTION:-} ]]; then\n    export BROWSER=wskit-browser-hook\nfi\n"+
		"# END wskit browser-tunnel hook\n")...)
	if !bytes.Equal(got, want) {
		t.Fatal("hook did not preserve the existing shell bytes")
	}
	info, err := os.Stat(u.zshenv)
	must(t, err)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("shell file mode = %v", info.Mode())
	}
	for _, tt := range []struct{ label, connection, want string }{
		{label: "local", want: "local-browser"},
		{label: "SSH", connection: "connection", want: hookProgram},
	} {
		t.Run(tt.label, func(t *testing.T) {
			if _, err := os.Stat("/bin/zsh"); errors.Is(err, fs.ErrNotExist) {
				t.Skip("zsh is unavailable")
			}
			// #nosec G204 -- the shell sources only the fixture created by this test.
			cmd := exec.CommandContext(t.Context(), "/bin/zsh", "-dfc", `source "$1"; print -r -- "$BROWSER"`, "zsh", u.zshenv)
			cmd.Env = []string{"SSH_CONNECTION=" + tt.connection}
			out, err := cmd.Output()
			must(t, err)
			if strings.TrimSuffix(string(out), "\n") != tt.want {
				t.Fatalf("BROWSER = %q, want %q", out, tt.want)
			}
		})
	}
	disable := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookDisable})
	run(t, e, disable, plan(t, e, disable))
	assertFile(t, u.zshenv, initial)
	undo(t, e, disable, lastReceipt(t, journal))
	assertFile(t, u.zshenv, want)
	undo(t, e, u, enableReceipt)
	assertFile(t, u.zshenv, initial)
}

func TestHookRevertPreservesEditsOnBothSides(t *testing.T) {
	home, e, journal := setupEngine(t)
	u := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookEnable})
	write(t, u.zshenv, []byte("# Before\r\n# Unterminated"))
	run(t, e, u, plan(t, e, u))
	r := lastReceipt(t, journal)
	got, err := os.ReadFile(u.zshenv)
	must(t, err)
	got = bytes.Replace(got, []byte("# Before"), []byte("# Edited before"), 1)
	after := []byte("# Added after without a newline")
	write(t, u.zshenv, append(got, after...))
	undo(t, e, u, r)
	assertFile(t, u.zshenv, append([]byte("# Edited before\r\n# Unterminated\n"), after...))
}

func TestRevertRefusesForeignTargets(t *testing.T) {
	for _, tt := range []struct {
		name   string
		suffix string
	}{
		{name: "file"},
		{name: "xattr", suffix: "#xattr:com.apple.macl"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var writes int
			home, e, journal := setupEngine(t)
			u := newUnit(t, Options{Home: home, HostChanges: []HostChange{{Action: HostSet, Alias: lab, HostName: labName}}})
			foreign := newUnit(t, Options{Home: t.TempDir()})
			run(t, e, u, plan(t, e, u))
			r := lastReceipt(t, journal)
			hosts, err := readFile(t.Context(), u.hostFile)
			must(t, err)
			config, err := readFile(t.Context(), u.sshConfig)
			must(t, err)
			// A restore rewrites identical bytes, so bytes alone cannot show
			// one. A rewrite gives a new inode and drops the attribute.
			const attr = "com.example.wskit-test"
			if runtime.GOOS == darwinOS {
				must(t, unix.Setxattr(u.hostFile, attr, []byte("kept"), 0))
			}
			stats := statFiles(t, u.hostFile, u.sshConfig)
			// Revert reads the receipt in reverse. Put the unknown target first
			// so the known edits have been prepared when it is reached.
			foreignChange := contract.AppliedChange{Change: contract.Change{
				Target: foreign.hostFile + tt.suffix, Action: contract.ActionRemove,
			}}
			r.Changes = append([]contract.AppliedChange{foreignChange}, r.Changes...)
			step := revertStep{Unit: u, receipt: r, writes: &writes}
			err = e.Apply(t.Context(), step, contract.Plan{Unit: u.ID()})
			if !errors.Is(err, ErrConfig) || !errors.Is(err, contract.ErrApplyPreflight) {
				t.Errorf("revert error = %v, want a preflight ErrConfig", err)
			}
			if errors.Is(err, engine.ErrApplyFailed) {
				t.Errorf("revert error = %v, want no restore", err)
			}
			if writes != 0 {
				t.Errorf("revert changed %d files, want zero", writes)
			}
			assertIdleFailed(t, journal, r.RunID)
			assertFile(t, u.hostFile, hosts)
			assertFile(t, u.sshConfig, config)
			assertSameFiles(t, stats)
			if runtime.GOOS == darwinOS {
				buf := make([]byte, 16)
				n, err := unix.Getxattr(u.hostFile, attr, buf)
				if err != nil {
					t.Errorf("host file lost its extended attribute: %v", err)
				} else if string(buf[:n]) != "kept" {
					t.Errorf("host file attribute = %q, want kept", buf[:n])
				}
			}
			assertMissing(t, foreign.hostFile)
		})
	}
}

// A failure after the first write must still restore, so preflight stays
// limited to refusals that come before any change. The restore keeps and names
// the edit that made the second write fail.
func TestRevertFailureAfterWriteRestores(t *testing.T) {
	var writes int
	edited := []byte("# Edited during revert\n")
	home, e, journal := setupEngine(t)
	u := newUnit(t, Options{Home: home, HostChanges: []HostChange{{Action: HostSet, Alias: lab, HostName: labName}}})
	run(t, e, u, plan(t, e, u))
	r := lastReceipt(t, journal)
	config, err := readFile(t.Context(), u.sshConfig)
	must(t, err)
	step := revertStep{Unit: u, receipt: r, writes: &writes, beforeWrite: func(n int) {
		// Revert removes the Include first. Change the host file so its
		// removal, the second write, fails.
		if n == 2 {
			write(t, u.hostFile, edited)
		}
	}}
	err = e.Apply(t.Context(), step, contract.Plan{Unit: u.ID()})
	if !errors.Is(err, engine.ErrFilesLeft) || errors.Is(err, contract.ErrApplyPreflight) {
		t.Errorf("revert error = %v, want a failure that leaves the edited file", err)
	}
	var left *engine.FilesLeftError
	if !errors.As(err, &left) || len(left.Files) != 1 || left.Files[0].Path != u.hostFile || !strings.Contains(left.Error(), u.hostFile) {
		t.Errorf("revert error = %v, want it to name only %s", err, u.hostFile)
	}
	if writes != 2 {
		t.Errorf("revert attempted %d writes, want a failure at the second", writes)
	}
	assertIdleFailed(t, journal, r.RunID)
	assertFile(t, u.hostFile, edited)
	assertFile(t, u.sshConfig, config)
}

func statFiles(t *testing.T, paths ...string) map[string]fs.FileInfo {
	t.Helper()
	stats := make(map[string]fs.FileInfo, len(paths))
	for _, path := range paths {
		info, err := os.Lstat(path)
		must(t, err)
		stats[path] = info
	}
	return stats
}

// assertSameFiles checks that each file keeps its inode and modification time.
func assertSameFiles(t *testing.T, before map[string]fs.FileInfo) {
	t.Helper()
	for path, was := range before {
		now, err := os.Lstat(path)
		must(t, err)
		if !os.SameFile(was, now) || !was.ModTime().Equal(now.ModTime()) {
			t.Errorf("%s was rewritten", filepath.Base(path))
		}
	}
}

// assertIdleFailed checks that a new run ended idle with a failed receipt.
func assertIdleFailed(t *testing.T, journal string, previous contract.RunID) {
	t.Helper()
	// #nosec G304 -- the journal belongs to the test.
	data, err := os.ReadFile(filepath.Join(journal, "record.json"))
	must(t, err)
	var record engine.Record
	must(t, json.Unmarshal(data, &record))
	if record.Status != engine.StatusIdle {
		t.Errorf("record status = %q, want idle", record.Status)
	}
	r := lastReceipt(t, journal)
	if r.RunID == previous || r.Outcome != contract.OutcomeFailed {
		t.Errorf("receipt %s outcome = %q, want a new failed receipt", r.RunID, r.Outcome)
	}
}

func TestRevertPreservesSeparatorAfterUnterminatedMarker(t *testing.T) {
	b := hookBlock()
	backup := []byte("# Before\n" + b.begin() + "\n# Prior managed body\n" + b.end())
	applied, err := b.edit(backup, true)
	must(t, err)
	after := []byte("# Added after\n")
	cur := append(slices.Clone(applied), after...)
	got, err := b.revert(cur, backup, digest(applied))
	must(t, err)
	want := append(append(slices.Clone(backup), '\n'), after...)
	if !bytes.Equal(got, want) {
		t.Fatalf("revert merged the end marker and a foreign line: %q", got)
	}
}

func TestApplyOnFreshHomeAndRejectStalePreview(t *testing.T) {
	home, e, journal := setupEngine(t)
	u := newUnit(t, Options{Home: home, HostChanges: []HostChange{{Action: HostSet, Alias: lab, HostName: labName}}})
	p := plan(t, e, u)
	assertMissing(t, filepath.Dir(u.sshConfig))
	must(t, os.Mkdir(filepath.Dir(u.sshConfig), 0o700))
	foreign := []byte("# Updated after preview\n")
	write(t, u.sshConfig, foreign)
	if err := e.Apply(t.Context(), u, p); !errors.Is(err, ErrDrift) {
		t.Fatalf("stale preview: got %v", err)
	}
	assertFile(t, u.sshConfig, foreign)
	assertMissing(t, u.hostFile)
	must(t, os.Remove(u.sshConfig))
	must(t, os.Remove(filepath.Dir(u.sshConfig)))

	run(t, e, u, plan(t, e, u))
	for _, path := range []string{u.hostFile, u.sshConfig} {
		info, err := os.Stat(path)
		must(t, err)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s has mode %v", filepath.Base(path), info.Mode())
		}
	}
	checkSSH(t, u, labName)
	undo(t, e, u, lastReceipt(t, journal))
	assertMissing(t, u.hostFile)
	assertMissing(t, u.sshConfig)
}

func TestRemoveLastManagedBlock(t *testing.T) {
	home, e, journal := setupEngine(t)
	add := newUnit(t, Options{
		Home: home, OS: linuxOS, Hook: HookEnable,
		HostChanges: []HostChange{{Action: HostSet, Alias: lab, HostName: labName}},
	})
	remove := newUnit(t, Options{
		Home: home, OS: linuxOS, Hook: HookDisable,
		HostChanges: []HostChange{{Action: HostRemove, Alias: lab}},
	})
	run(t, e, add, plan(t, e, add))
	applied := make(map[string][]byte)
	for _, path := range []string{add.hostFile, add.sshConfig, add.zshenv} {
		data, err := os.ReadFile(path) //nolint:gosec // test files under t.TempDir
		must(t, err)
		applied[path] = data
	}
	for _, ch := range plan(t, e, add).Changes {
		if ch.Action != contract.ActionNone {
			t.Fatalf("repeat plan has change %+v", ch)
		}
	}
	run(t, e, remove, plan(t, e, remove))
	for path := range applied {
		assertMissing(t, path)
	}
	undo(t, e, remove, lastReceipt(t, journal))
	for path, want := range applied {
		assertFile(t, path, want)
	}
}

func TestRemoveManagedBlockPreservesExistingFiles(t *testing.T) {
	original := []byte("# Original\n")
	later := []byte("# Later\r\n")
	for _, block := range []managedBlock{includeBlock(), hookBlock()} {
		for _, tc := range []struct {
			name          string
			initial       []byte
			stripOriginal bool
			appendForeign []byte
			want          []byte
		}{
			{name: "existing empty file", initial: []byte{}, want: []byte{}},
			{name: "existing file with original bytes removed", initial: original, stripOriginal: true, want: []byte{}},
			{name: "kit-created file with later foreign bytes", appendForeign: later, want: later},
		} {
			t.Run(block.name+"/"+tc.name, func(t *testing.T) {
				data, err := block.edit(tc.initial, true)
				must(t, err)
				if tc.stripOriginal {
					data = bytes.Replace(data, original, nil, 1)
				}
				data = append(data, tc.appendForeign...)
				got, err := block.edit(data, false)
				must(t, err)
				if got == nil || !bytes.Equal(got, tc.want) {
					t.Fatalf("remaining file bytes = %q, want %q in an existing file", got, tc.want)
				}
			})
		}
	}
}

func TestRefusesEditAfterBackupWithoutOverwritingIt(t *testing.T) {
	foreign := []byte("# Updated while apply was starting\n")
	var editErr error
	home, e, _ := setupEngine(t)
	u := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookEnable})
	path := u.zshenv
	write(t, path, []byte("# Original\n"))
	p := plan(t, e, u)
	step := beforeApplyStep{
		Unit: u,
		before: func() {
			// #nosec G703 -- the test writes only to its temporary path.
			editErr = os.WriteFile(path, foreign, 0o600)
		},
	}
	if err := e.Apply(t.Context(), step, p); !errors.Is(err, ErrDrift) {
		t.Fatalf("stale preview after backup: got %v", err)
	}
	must(t, editErr)
	assertFile(t, path, foreign)
}

func TestPlatformAndTopologySkips(t *testing.T) {
	home, e, _ := setupEngine(t)
	host := HostChange{Action: HostSet, Alias: lab, HostName: labName}
	mac := newUnit(t, Options{Home: home, OS: darwinOS, Hook: HookEnable, HostChanges: []HostChange{host}})
	write(t, mac.zshenv, []byte("# The client keeps this file.\n"))
	macPlan := plan(t, e, mac)
	if len(macPlan.BlockedBy) != 1 || macPlan.BlockedBy[0] != macHookReason || len(macPlan.Changes) != 2 {
		t.Fatalf("macOS plan: %+v", macPlan)
	}
	run(t, e, mac, macPlan)
	assertFile(t, mac.zshenv, []byte("# The client keeps this file.\n"))
	u := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookEnable, HostChanges: []HostChange{host}})
	// A skipped plan must not even try to read or back up the hook target.
	must(t, os.Remove(u.zshenv))
	must(t, os.Symlink(u.sshConfig, u.zshenv))
	p, err := e.Plan(t.Context(), u, contract.Inputs{Topology: contract.TopologySeparate})
	must(t, err)
	if !skipped(p) || len(p.BlockedBy) != 1 || p.BlockedBy[0] != separateReason {
		t.Fatalf("separate-account plan: %+v", p)
	}
	must(t, e.Apply(t.Context(), u, p))
	verified, err := u.Verify(t.Context(), p)
	must(t, err)
	if verified.Outcome != contract.OutcomeSkipped {
		t.Fatalf("skipped verify: %+v", verified)
	}
}

func TestRefusesForeignOrAmbiguousFiles(t *testing.T) {
	for _, tt := range []struct {
		name  string
		write func(t *testing.T, u *Unit)
	}{
		{"unowned host file", func(t *testing.T, u *Unit) {
			write(t, u.hostFile, []byte("Host foreign\n    HostName foreign.example.com\n"))
		}},
		{"duplicate markers", func(t *testing.T, u *Unit) {
			write(t, u.sshConfig, []byte(includeBlock().begin()+"\n"+includeBlock().begin()+"\n"))
		}},
		{"unpaired marker", func(t *testing.T, u *Unit) {
			write(t, u.zshenv, []byte(hookBlock().end()+"\n"))
		}},
		{"symlink", func(t *testing.T, u *Unit) { must(t, os.Symlink(u.hostFile, u.sshConfig)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home, _, _ := setupEngine(t)
			u := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookEnable, HostChanges: []HostChange{
				{Action: HostSet, Alias: lab, HostName: labName},
			}})
			must(t, os.MkdirAll(filepath.Dir(u.hostFile), 0o700))
			tt.write(t, u)
			if _, err := u.Plan(t.Context(), contract.Inputs{}); err == nil {
				t.Fatal("planned an unsafe edit")
			}
		})
	}
}

func TestValidateAlias(t *testing.T) {
	for _, alias := range []string{"a", "0-lab", "lab-", strings.Repeat("x", 63)} {
		must(t, ValidateAlias(alias))
	}
	for _, alias := range []string{"", "-lab", "LAB", "lab_*", "*", "!lab", "a b", "a;b", "a$(id)", "a\nb", "a\x00b", "café", strings.Repeat("x", 64)} {
		if err := ValidateAlias(alias); !errors.Is(err, ErrInvalidAlias) {
			t.Errorf("accepted invalid alias %q", alias)
		}
	}
	for _, name := range []string{"-arg", "name;id", "a\nProxyCommand id", "192.0.2.1", "2130706433", "0x7f000001", "a..b", "::1", "name%h", "name#comment"} {
		if validHostName(name) {
			t.Errorf("accepted invalid DNS name %q", name)
		}
	}
}

func FuzzValidateAlias(f *testing.F) {
	for _, alias := range []string{"", lab, "a\nHost *", "-oProxyCommand", "a;b", "é", strings.Repeat("x", 63), strings.Repeat("x", 64)} {
		f.Add(alias)
	}
	oracle := regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	f.Fuzz(func(t *testing.T, alias string) {
		got := ValidateAlias(alias) == nil
		if got != oracle.MatchString(alias) {
			t.Fatalf("alias %q: accepted = %v", alias, got)
		}
		if got {
			data := renderHosts(map[string]string{alias: labName})
			hosts, err := readHosts(data)
			must(t, err)
			if len(hosts) != 1 || hosts[alias] != labName {
				t.Fatal("alias changed the SSH stanza")
			}
		}
	})
}

func setupEngine(t *testing.T) (string, *engine.Engine, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	home := filepath.Join(root, "account")
	must(t, os.Mkdir(home, 0o700))
	table := platformtest.NewProcessTable("boot")
	journal := filepath.Join(root, "journal")
	e, err := engine.New(engine.Options{
		JournalDir: journal, HostLock: filepath.Join(root, "host.lock"), Scope: contract.ScopeUser,
		Containment: platformtest.NewContainment(table), Inspector: table.Inspector(table.Spawn()),
	})
	must(t, err)
	seedAccountBaseline(t, journal)
	return home, e, journal
}

func seedAccountBaseline(t *testing.T, journalDir string) {
	t.Helper()
	view := contract.StateView{}
	dig, err := engine.StateDigest(view)
	must(t, err)
	rec := contract.BaselineRecord{
		Version:     engine.BaselineRecordVersion,
		Label:       contract.BaselineLabelPreKit,
		Scope:       contract.ScopeUser,
		CapturedAt:  time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC),
		Coverage:    contract.BaselineCoverage(),
		StateDigest: dig,
		State:       view,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	must(t, err)
	must(t, os.WriteFile(filepath.Join(journalDir, engine.BaselineRecordFile), append(data, '\n'), 0o600))
}

func newUnit(t *testing.T, o Options) *Unit {
	t.Helper()
	u, err := New(o)
	must(t, err)
	return u
}

func plan(t *testing.T, e *engine.Engine, u *Unit) contract.Plan {
	t.Helper()
	p, err := e.Plan(t.Context(), u, contract.Inputs{Topology: contract.TopologySingle})
	must(t, err)
	return p
}

func run(t *testing.T, e *engine.Engine, u *Unit, p contract.Plan) {
	t.Helper()
	must(t, e.Apply(t.Context(), u, p))
	r, err := u.Verify(t.Context(), p)
	must(t, err)
	if r.Outcome != contract.OutcomeVerified {
		t.Fatalf("verify: %+v", r)
	}
}

type sinkFunc func(contract.Event)

func (f sinkFunc) Deliver(ev contract.Event) { f(ev) }

func TestFreshInstallNotReportedAsDriftAndDetectsManagedDrift(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	home := filepath.Join(root, "account")
	must(t, os.Mkdir(home, 0o700))
	sshDir := filepath.Join(home, ".ssh")
	must(t, os.Mkdir(sshDir, 0o700))
	write(t, filepath.Join(sshDir, "config"), []byte("# Existing SSH config without managed block\n"))
	write(t, filepath.Join(home, ".zshenv"), []byte("# Existing zshenv without managed block\n"))

	var planWarnings []string
	table := platformtest.NewProcessTable("boot-m1")
	e, err := engine.New(engine.Options{
		JournalDir:      filepath.Join(root, "journal"),
		HostLock:        filepath.Join(root, "host.lock"),
		Scope:           contract.ScopeUser,
		PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, root),
		Containment:     platformtest.NewContainment(table),
		Inspector:       table.Inspector(table.Spawn()),
		Sink: sinkFunc(func(ev contract.Event) {
			if ev.Step == contract.StepPlan && ev.Kind == contract.EventWarning {
				planWarnings = append(planWarnings, ev.Text)
			}
		}),
	})
	must(t, err)

	u := newUnit(t, Options{
		Home:        home,
		OS:          linuxOS,
		Hook:        HookEnable,
		HostChanges: []HostChange{{Action: HostSet, Alias: lab, HostName: labName}},
	})
	ctx := t.Context()

	// Fresh install must not be reported as drift.
	st, err := e.Status(ctx, u)
	must(t, err)
	if st.Applied || len(st.Drift) != 0 {
		t.Fatalf("fresh status = %+v, want Applied=false and empty Drift", st)
	}
	p := plan(t, e, u)
	if len(planWarnings) != 0 {
		t.Fatalf("fresh install emitted plan drift warnings: %v", planWarnings)
	}
	run(t, e, u, p)

	// Foreign edits outside managed blocks must not be reported as drift.
	sshData, err := os.ReadFile(u.sshConfig)
	must(t, err)
	write(t, u.sshConfig, append(sshData, []byte("# Foreign ssh edit\n")...))
	zshData, err := os.ReadFile(u.zshenv)
	must(t, err)
	write(t, u.zshenv, append([]byte("# Foreign zsh edit\n"), zshData...))
	st, err = e.Status(ctx, u)
	must(t, err)
	if !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("status after foreign edits = %+v, want Applied=true and no Drift", st)
	}

	// Manual edit to the managed host file before planning must be reported as drift.
	tamperedHost := renderHosts(map[string]string{lab: "tampered.example"})
	write(t, u.hostFile, tamperedHost)
	planWarnings = nil
	pDrifted := plan(t, e, u)
	if len(planWarnings) == 0 || !strings.Contains(planWarnings[0], u.hostFile) {
		t.Fatalf("expected drift warning for %s, got %v", u.hostFile, planWarnings)
	}
	if err := e.Apply(ctx, u, pDrifted); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("Apply with tampered host file = %v, want ErrDriftFound", err)
	}
	assertFile(t, u.hostFile, tamperedHost)
	must(t, e.ApplyWithDrift(ctx, u, pDrifted, engine.DriftReapply))
	assertFile(t, u.hostFile, renderHosts(map[string]string{lab: labName}))

	// Manual edit inside the managed include block must be reported as drift.
	sshData, err = os.ReadFile(u.sshConfig)
	must(t, err)
	tamperedSSH := bytes.Replace(sshData, []byte("Include ~/.ssh/config.d/agent-workstations"), []byte("Include ~/.ssh/other"), 1)
	write(t, u.sshConfig, tamperedSSH)
	pDrifted = plan(t, e, u)
	if err := e.Apply(ctx, u, pDrifted); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("Apply with tampered include block = %v, want ErrDriftFound", err)
	}
	must(t, e.ApplyWithDrift(ctx, u, pDrifted, engine.DriftReapply))

	// Manual edit inside the managed hook block must be reported as drift.
	zshData, err = os.ReadFile(u.zshenv)
	must(t, err)
	tamperedZsh := bytes.Replace(zshData, []byte(hookProgram), []byte("custom-browser"), 1)
	write(t, u.zshenv, tamperedZsh)
	pDrifted = plan(t, e, u)
	if err := e.Apply(ctx, u, pDrifted); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("Apply with tampered hook block = %v, want ErrDriftFound", err)
	}
	must(t, e.ApplyWithDrift(ctx, u, pDrifted, engine.DriftReapply))

	// Deleting the host file while the include block remains is drift.
	must(t, os.Remove(u.hostFile))
	st, err = e.Status(ctx, u)
	must(t, err)
	if st.Applied || !slices.Contains(st.Drift, u.hostFile) {
		t.Fatalf("status after deleting hostFile = %+v, want drift on %s", st, u.hostFile)
	}
}

func TestCompleteHookBlockRemovalRequiresDriftChoice(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	home := filepath.Join(root, "account")
	must(t, os.Mkdir(home, 0o700))
	initialZsh := []byte("# Existing zshenv without managed block\n")
	zshenvPath := filepath.Join(home, ".zshenv")
	write(t, zshenvPath, initialZsh)

	journal := filepath.Join(root, "journal")
	hostLock := filepath.Join(root, "host.lock")
	newEngine := func(boot string, warnings *[]string) *engine.Engine {
		t.Helper()
		table := platformtest.NewProcessTable(boot)
		opts := engine.Options{
			JournalDir:      journal,
			HostLock:        hostLock,
			Scope:           contract.ScopeUser,
			PublicExportDir: enginetest.SeedPublicBaselineReceipt(t, root),
			Containment:     platformtest.NewContainment(table),
			Inspector:       table.Inspector(table.Spawn()),
		}
		if warnings != nil {
			opts.Sink = sinkFunc(func(ev contract.Event) {
				if ev.Step == contract.StepPlan && ev.Kind == contract.EventWarning {
					*warnings = append(*warnings, ev.Text)
				}
			})
		}
		e, err := engine.New(opts)
		must(t, err)
		return e
	}

	var planWarnings []string
	e := newEngine("boot-hook-1", &planWarnings)
	enable := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookEnable})
	disable := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookDisable})
	ctx := t.Context()

	// Fresh install on existing .zshenv must not report drift.
	st, err := e.Status(ctx, enable)
	must(t, err)
	if st.Applied || len(st.Drift) != 0 {
		t.Fatalf("fresh status = %+v, want Applied=false and empty Drift", st)
	}
	run(t, e, enable, plan(t, e, enable))
	if len(planWarnings) != 0 {
		t.Fatalf("fresh install emitted drift warnings: %v", planWarnings)
	}
	// A no-op repeat apply leaves a newer verified receipt with empty Changes;
	// drift detection must still resolve the earlier verified backup run.
	run(t, e, enable, plan(t, e, enable))

	// Foreign edits outside the managed hook block remain non-drift.
	withHook, err := os.ReadFile(zshenvPath) //nolint:gosec // test fixture path under t.TempDir
	must(t, err)
	withForeign := append([]byte("# Foreign zsh edit\n"), withHook...)
	write(t, zshenvPath, withForeign)
	st, err = e.Status(ctx, enable)
	must(t, err)
	if !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("status after foreign edit = %+v, want Applied=true and no Drift", st)
	}

	// Completely removing the previously verified hook block before planning
	// must report drift across restarts and refuse ordinary Apply.
	stripped := append([]byte("# Foreign zsh edit\n"), initialZsh...)
	write(t, zshenvPath, stripped)
	planWarnings = nil
	restarted := newEngine("boot-hook-2", &planWarnings)
	st, err = restarted.Status(ctx, enable)
	must(t, err)
	if st.Applied || !slices.Contains(st.Drift, zshenvPath) {
		t.Fatalf("status after complete hook block removal = %+v, want Applied=false and drift on %s", st, zshenvPath)
	}
	pDrifted := plan(t, restarted, enable)
	if len(planWarnings) == 0 || !strings.Contains(planWarnings[0], zshenvPath) {
		t.Fatalf("expected plan drift warning for %s, got %v", zshenvPath, planWarnings)
	}
	if err := restarted.Apply(ctx, enable, pDrifted); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("ordinary Apply after hook block removal = %v, want ErrDriftFound", err)
	}
	assertFile(t, zshenvPath, stripped)
	if err := restarted.ApplyWithDrift(ctx, enable, pDrifted, engine.DriftAdopt); !errors.Is(err, engine.ErrDriftFound) || !errors.Is(err, engine.ErrAdoptPending) {
		t.Fatalf("ApplyWithDrift(adopt) = %v, want ErrDriftFound + ErrAdoptPending", err)
	}
	assertFile(t, zshenvPath, stripped)

	// Explicit re-apply reconciles the deleted block and clears drift.
	must(t, restarted.ApplyWithDrift(ctx, enable, pDrifted, engine.DriftReapply))
	st, err = restarted.Status(ctx, enable)
	must(t, err)
	if !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("status after DriftReapply = %+v, want Applied=true and no Drift", st)
	}

	// Deleting the entire .zshenv file after verified apply is also drift.
	must(t, os.Remove(zshenvPath))
	pMissing := plan(t, restarted, enable)
	if err := restarted.Apply(ctx, enable, pMissing); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("ordinary Apply after removing .zshenv = %v, want ErrDriftFound", err)
	}
	assertMissing(t, zshenvPath)
	must(t, restarted.ApplyWithDrift(ctx, enable, pMissing, engine.DriftReapply))

	// Intentional disable on a clean verified hook must not report drift.
	st, err = restarted.Status(ctx, disable)
	must(t, err)
	if st.Applied || len(st.Drift) != 0 {
		t.Fatalf("status before intentional disable = %+v, want Applied=false and no Drift", st)
	}
	run(t, restarted, disable, plan(t, restarted, disable))
	assertMissing(t, zshenvPath)

	// After verified disable, creating a foreign .zshenv without a hook block
	// is not drift, and re-enabling works without a drift choice.
	write(t, zshenvPath, initialZsh)
	st, err = restarted.Status(ctx, disable)
	must(t, err)
	if !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("status after disable + foreign file = %+v, want Applied=true and no Drift", st)
	}
	run(t, restarted, enable, plan(t, restarted, enable))
	run(t, restarted, disable, plan(t, restarted, disable))
	assertFile(t, zshenvPath, initialZsh)

	// Foreign edits after an in-place disable (ActionReplace) are not drift,
	// and intentional re-enable still succeeds without a drift choice.
	afterDisableForeign := append(slices.Clone(initialZsh), []byte("# Edited while disabled\n")...)
	write(t, zshenvPath, afterDisableForeign)
	st, err = restarted.Status(ctx, disable)
	must(t, err)
	if !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("status after in-place disable + foreign edit = %+v, want Applied=true and no Drift", st)
	}
	st, err = restarted.Status(ctx, enable)
	must(t, err)
	if st.Applied || len(st.Drift) != 0 {
		t.Fatalf("enable status after in-place disable = %+v, want Applied=false and no Drift", st)
	}

	// Manually re-adding a hook block after a verified disable is drift.
	readded, err := hookBlock().edit(afterDisableForeign, true)
	must(t, err)
	write(t, zshenvPath, readded)
	st, err = restarted.Status(ctx, disable)
	must(t, err)
	if st.Applied || !slices.Contains(st.Drift, zshenvPath) {
		t.Fatalf("status after manual hook re-addition = %+v, want drift on %s", st, zshenvPath)
	}
}

func TestCompleteKitCreatedHookRemovalRequiresDriftChoice(t *testing.T) {
	home, e, _ := setupEngine(t)
	enable := newUnit(t, Options{Home: home, OS: linuxOS, Hook: HookEnable})
	ctx := t.Context()

	// Fresh install creating .zshenv (ActionCreate) must not report drift.
	run(t, e, enable, plan(t, e, enable))

	// Replacing the kit-created file with foreign-only bytes (removing the hook
	// block completely) must report drift and block ordinary Apply.
	foreignOnly := []byte("# Replaced with foreign config\n")
	write(t, enable.zshenv, foreignOnly)
	pDrifted := plan(t, e, enable)
	if err := e.Apply(ctx, enable, pDrifted); !errors.Is(err, engine.ErrDriftFound) {
		t.Fatalf("ordinary Apply after removing kit-created hook block = %v, want ErrDriftFound", err)
	}
	assertFile(t, enable.zshenv, foreignOnly)
	must(t, e.ApplyWithDrift(ctx, enable, pDrifted, engine.DriftReapply))

	// Deleting the kit-created file altogether must also report drift.
	must(t, os.Remove(enable.zshenv))
	st, err := e.Status(ctx, enable)
	must(t, err)
	if st.Applied || !slices.Contains(st.Drift, enable.zshenv) {
		t.Fatalf("status after deleting kit-created .zshenv = %+v, want drift on %s", st, enable.zshenv)
	}
}

func lastReceipt(t *testing.T, journal string) contract.Receipt {
	t.Helper()
	// #nosec G304 -- the journal belongs to the test.
	data, err := os.ReadFile(filepath.Join(journal, "record.json"))
	must(t, err)
	var record engine.Record
	must(t, json.Unmarshal(data, &record))
	// #nosec G304 -- this is the test engine's own receipt.
	data, err = os.ReadFile(filepath.Join(journal, "receipts", string(record.RunID)+".json"))
	must(t, err)
	var r contract.Receipt
	must(t, json.Unmarshal(data, &r))
	return r
}

type beforeApplyStep struct {
	*Unit
	before func()
}

func (s beforeApplyStep) Apply(ctx context.Context, tx contract.Tx, p contract.Plan) error {
	if s.before != nil {
		s.before()
	}
	return s.Unit.Apply(ctx, tx, p)
}

type countingFileTx struct {
	contract.Tx
	contract.FileTx
	writes *int
	// beforeWrite, when set, runs before the nth write attempt.
	beforeWrite func(n int)
}

func (c countingFileTx) attempt() {
	*c.writes++
	if c.beforeWrite != nil {
		c.beforeWrite(*c.writes)
	}
}

func (c countingFileTx) WriteFile(ctx context.Context, path string, data []byte, perm fs.FileMode, owner contract.Owner) error {
	c.attempt()
	return c.Tx.WriteFile(ctx, path, data, perm, owner)
}

func (c countingFileTx) EnsureBlock(ctx context.Context, path string, block contract.ManagedBlock) error {
	c.attempt()
	return c.Tx.EnsureBlock(ctx, path, block)
}

func (c countingFileTx) RemoveBlock(ctx context.Context, path string, id contract.BlockID) error {
	c.attempt()
	return c.Tx.RemoveBlock(ctx, path, id)
}

func (c countingFileTx) Remove(ctx context.Context, path string) error {
	c.attempt()
	return c.Tx.Remove(ctx, path)
}

func (c countingFileTx) ReplaceFile(ctx context.Context, path string, before contract.Digest, data []byte) error {
	c.attempt()
	return c.FileTx.ReplaceFile(ctx, path, before, data)
}

type revertStep struct {
	*Unit
	receipt     contract.Receipt
	writes      *int
	beforeWrite func(n int)
}

func (s revertStep) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	if s.writes != nil {
		if ftx, ok := tx.(contract.FileTx); ok {
			tx = countingFileTx{Tx: tx, FileTx: ftx, writes: s.writes, beforeWrite: s.beforeWrite}
		}
	}
	return s.Revert(ctx, tx, s.receipt)
}

func (s revertStep) Verify(ctx context.Context, _ contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeVerified}, ctx.Err()
}

// T1 exposes Apply but has no revert runner. Run Unit.Revert inside a real
// transaction so the tests exercise backup lookup and atomic file operations.
func undo(t *testing.T, e *engine.Engine, u *Unit, r contract.Receipt) {
	t.Helper()
	step := revertStep{Unit: u, receipt: r}
	must(t, e.Apply(t.Context(), step, contract.Plan{Unit: u.ID()}))
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	// #nosec G304 -- the caller supplies a fixture filename.
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "tunnel", name))
	must(t, err)
	return data
}

func write(t *testing.T, path string, content []byte) {
	t.Helper()
	// #nosec G703 -- the path is inside the test's temporary directory.
	must(t, os.WriteFile(path, content, 0o600))
}

func assertFile(t *testing.T, path string, want []byte) {
	t.Helper()
	// #nosec G304 -- the caller supplies a test fixture or temporary path.
	got, err := os.ReadFile(path)
	must(t, err)
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from expected bytes\ngot:  %q\nwant: %q", filepath.Base(path), got, want)
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected %s to be absent, got %v", filepath.Base(path), err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
