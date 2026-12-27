package gitidentity

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

const (
	labName   = "Lab Agent"
	labEmail  = "agent@example.com"
	ownConfig = "[core]\n\teditor = vi\n"
)

func labInputs(name, email string) contract.Inputs {
	return contract.Inputs{Config: map[contract.ConfigKey]string{ConfigKeyName: name, ConfigKeyEmail: email}}
}

func newLab(t *testing.T) (home string, u *Unit) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if u, err = New(Options{Home: home}); err != nil {
		t.Fatal(err)
	}
	return home, u
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// read returns "(absent)" for a file that is not there.
func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // a file of the test
	if errors.Is(err, os.ErrNotExist) {
		return "(absent)"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestValuesThatAreRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, email, want string }{
		{"", labEmail, "git.name is missing"},
		{labName, "", "git.email is missing"},
		{labName, "agent", "git.email is not an email address"},
		{labName, "agent@", "git.email is not an email address"},
		{labName, "a@b@example.com", "git.email is not an email address"},
		{labName, "my agent@example.com", "git.email is not an email address"},
		{"Lab <Agent>", labEmail, "git.name must be one line"},
		{"Lab\nAgent", labEmail, "git.name must be one line"},
		{" Lab Agent", labEmail, "git.name must be one line"},
		{strings.Repeat("a", maxValueBytes+1), labEmail, "git.name must be one line"},
	} {
		_, u := newLab(t)
		p, err := u.Plan(t.Context(), labInputs(tc.name, tc.email))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(p.BlockedBy, "; "); !strings.Contains(got, tc.want) || len(p.Changes) != 0 {
			t.Errorf("name %q, address %q: blocked by %q with %d changes, want %q", tc.name, tc.email, got, len(p.Changes), tc.want)
		}
		if err := u.Apply(t.Context(), nil, p); !errors.Is(err, ErrBlocked) {
			t.Errorf("apply of a blocked plan = %v", err)
		}
	}
}

// wrote is a last apply that wrote these files.
func wrote(paths ...string) *contract.Receipt {
	r := &contract.Receipt{Unit: contract.UnitGitIdentity}
	for _, path := range paths {
		r.Changes = append(r.Changes, contract.AppliedChange{Change: contract.Change{Target: path}})
	}
	return r
}

// What no journal of the kit knows is somebody else's, whatever it holds.
func TestWhatTheJournalDoesNotKnowBlocksThePlan(t *testing.T) {
	t.Parallel()
	block := BlockBegin + "\n" + Block().Body + BlockEnd + "\n"
	for name, tc := range map[string]struct{ file, text string }{
		"a block with a setting":  {ConfigFilename, BlockBegin + "\n[user]\n\tname = Somebody\n" + BlockEnd + "\n"},
		"the block of the kit":    {ConfigFilename, block},
		"half a block":            {ConfigFilename, BlockEnd + "\n"},
		"a file for the identity": {IdentityFilename, string(Identity{Name: labName, Email: labEmail}.file())},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, u := newLab(t)
			path := filepath.Join(home, tc.file)
			write(t, path, tc.text)
			for _, last := range []*contract.Receipt{nil, wrote(filepath.Join(home, "another file"))} {
				for want, stayed := range map[string][]string{"wskit did not write it": nil, "arlier undo left ": {path}} {
					u.SetLast(last, stayed)
					p, err := u.Plan(t.Context(), labInputs(labName, labEmail))
					if err != nil {
						t.Fatal(err)
					}
					if got := strings.Join(p.BlockedBy, "; "); !strings.Contains(got, path) || !strings.Contains(got, want) || strings.Contains(got, "Somebody") {
						t.Fatalf("blocked by %q, want %s to be named with %q", got, path, want)
					}
				}
			}
		})
	}
}

// A plan over a file that somebody changed since the last apply has no name to
// show and writes nothing, also when nobody asks for differences before.
func TestAPlanOverAChangedFileWritesNothing(t *testing.T) {
	t.Parallel()
	home, u := newLab(t)
	config, identity := filepath.Join(home, ConfigFilename), filepath.Join(home, IdentityFilename)
	kit := Identity{Name: labName, Email: labEmail}.file()
	last := wrote(config, identity)
	last.Changes[1].After = digestBytes(kit)
	u.SetLast(last, nil)
	write(t, config, BlockBegin+"\n"+Block().Body+BlockEnd+"\n")
	for name, in := range map[string]contract.Inputs{"without values": {}, "with values": labInputs(labName, labEmail)} {
		write(t, identity, string(kit))
		p, err := u.Plan(t.Context(), in)
		if err != nil || len(p.BlockedBy) > 0 {
			t.Fatalf("%s: plan = %+v, %v", name, p, err)
		}
		if id, ok := u.Planned(p.ID); !ok || id.Name != labName {
			t.Errorf("%s: planned = %+v, %t", name, id, ok)
		}
		write(t, identity, "[user]\n\tname = Somebody\n\temail = somebody@example.com\n")
		// The plan from before the change does not write over it.
		if err := u.Apply(t.Context(), nil, p); !errors.Is(err, ErrPlanDrifted) {
			t.Errorf("%s: apply of the plan from before = %v", name, err)
		}
		if p, err = u.Plan(t.Context(), in); err != nil || len(p.BlockedBy) > 0 {
			t.Fatalf("%s: plan = %+v, %v", name, p, err)
		}
		if id, ok := u.Planned(p.ID); ok {
			t.Errorf("%s: planned = %+v, want none", name, id)
		}
		if notes := strings.Join(u.Notes(p.ID), "; "); !strings.Contains(notes, identity+" was changed") || strings.Contains(notes, "omebody") {
			t.Errorf("%s: notes = %q", name, notes)
		}
		if err := u.Apply(t.Context(), nil, p); !errors.Is(err, ErrPlanDrifted) {
			t.Errorf("%s: apply = %v, want ErrPlanDrifted", name, err)
		}
	}
	// Nobody can say what a file holds that cannot be read.
	if err := os.Chmod(identity, 0); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if p, err := u.Plan(t.Context(), contract.Inputs{}); err == nil {
			t.Errorf("plan over a file that cannot be read = %+v", p)
		}
	}
}

// What a person set for Git is named and never overridden without a word.
func TestSettingsOfAPersonBlockThePlan(t *testing.T) {
	t.Parallel()
	const other = "[user]\n\tname = Somebody\n"
	block := BlockBegin + "\n" + Block().Body + BlockEnd + "\n"
	for name, tc := range map[string]struct{ file, text, want string }{
		"another name":              {ConfigFilename, ownConfig + other, "line 4 sets user.name to another value"},
		"another address":           {ConfigFilename, "[user]\n\temail = other@example.com\n", "line 2 sets user.email to another value"},
		"the same values":           {ConfigFilename, "[user]\n\tname = " + labName + "\n\temail = " + labEmail + "\n", ""},
		"another file for a folder": {ConfigFilename, "[includeIf \"gitdir:~/work/\"]\n\tpath = work\n", "line 2 makes Git read another file"},
		"a name after the block":    {ConfigFilename, block + other, "line 6 sets user.name to another value"},
		"a file after the block":    {ConfigFilename, block + "[include]\n\tpath = colours\n", "line 6 makes Git read another file after the block of wskit"},
		"a condition after it":      {ConfigFilename, block + "[includeIf \"gitdir:~/work/\"]\n\tpath = work\n", "not checked: "},
		"the other file of Git":     {".config/git/config", other, "line 2 sets user.name to another value"},
		"a file with an error":      {ConfigFilename, "[user\n", "line 1"},
		"half a block":              {ConfigFilename, BlockBegin + "\n", "the lines that mark the block"},
		"an unrelated setting":      {ConfigFilename, ownConfig, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, u := newLab(t)
			write(t, filepath.Join(home, tc.file), tc.text)
			u.SetLast(wrote(filepath.Join(home, ConfigFilename)), nil)
			p, err := u.Plan(t.Context(), labInputs(labName, labEmail))
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(p.BlockedBy, "; ")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("blocked by %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "Somebody") {
				t.Errorf("the message repeats a value of the person: %q", got)
			}
		})
	}
}

func TestALinkBlocksThePlan(t *testing.T) {
	t.Parallel()
	home, u := newLab(t)
	write(t, filepath.Join(home, "dotfiles"), ownConfig)
	if err := os.Symlink("dotfiles", filepath.Join(home, ConfigFilename)); err != nil {
		t.Fatal(err)
	}
	p, err := u.Plan(t.Context(), labInputs(labName, labEmail))
	if err != nil || !strings.Contains(strings.Join(p.BlockedBy, "; "), "is a symlink") {
		t.Fatalf("blocked by %q, %v", p.BlockedBy, err)
	}
}

func TestTheOtherFileFollowsXDG(t *testing.T) {
	t.Parallel()
	home, _ := newLab(t)
	config := filepath.Join(home, "elsewhere")
	write(t, filepath.Join(config, "git", "config"), "[user]\n\tname = Somebody\n")
	u, err := New(Options{Home: home, ConfigHome: config})
	if err != nil {
		t.Fatal(err)
	}
	p, err := u.Plan(t.Context(), labInputs(labName, labEmail))
	if err != nil || !strings.Contains(strings.Join(p.BlockedBy, "; "), config) {
		t.Fatalf("blocked by %q, %v", p.BlockedBy, err)
	}
	if _, err := New(Options{Home: "relative"}); !errors.Is(err, ErrInvalidHome) {
		t.Fatalf("a home that is not absolute = %v", err)
	}
}

// undoStep runs the Revert of the unit as a step of the engine.
type undoStep struct {
	*Unit
	receipt contract.Receipt
}

func (s undoStep) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return s.Revert(ctx, tx, s.receipt)
}

func (s undoStep) Verify(context.Context, contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: s.ID(), Outcome: contract.OutcomeVerified}, nil
}

func (s undoStep) StatusWithReceipt(context.Context, *contract.Receipt) (contract.Status, error) {
	return contract.Status{Unit: s.ID()}, nil
}

func newLabEngine(t *testing.T) (e *engine.Engine, journal string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	journal = filepath.Join(root, "journal")
	table := platformtest.NewProcessTable("boot-git-identity")
	e, err = engine.New(engine.Options{
		JournalDir: journal, HostLock: filepath.Join(root, "host.lock"), Scope: contract.ScopeUser,
		Containment: platformtest.NewContainment(table), Inspector: table.Inspector(table.Spawn()),
	})
	if err != nil {
		t.Fatal(err)
	}
	return e, journal
}

func onlyReceipt(t *testing.T, journal string) contract.Receipt {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(journal, "receipts", "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("receipts = %q, %v, want one", files, err)
	}
	var r contract.Receipt
	if err := json.Unmarshal([]byte(read(t, files[0])), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestApplyVerifyStatusAndRevert(t *testing.T) {
	t.Parallel()
	home, u := newLab(t)
	config, identity := filepath.Join(home, ConfigFilename), filepath.Join(home, IdentityFilename)
	write(t, config, ownConfig)
	e, journal := newLabEngine(t)
	if err := e.RecordAccountBaseline(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	if st, err := u.Status(t.Context()); err != nil || st.Applied {
		t.Fatalf("status before = %+v, %v", st, err)
	}
	p, err := e.Plan(t.Context(), u, labInputs(labName, labEmail))
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := u.Planned(p.ID); !ok || id != (Identity{Name: labName, Email: labEmail}) {
		t.Fatalf("planned = %+v, %t", id, ok)
	}
	if err := e.Apply(t.Context(), u, p); err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, config), ownConfig+BlockBegin+"\n[include]\n\tpath = .gitconfig-wskit\n"+BlockEnd+"\n"; got != want {
		t.Fatalf("%s = %q, want %q", config, got, want)
	}
	if info, err := os.Stat(identity); err != nil || info.Mode().Perm() != filePerm {
		t.Fatalf("%s = %v, %v", identity, info, err)
	}
	if st, err := u.Status(t.Context()); err != nil || !st.Applied || len(st.Drift) != 0 {
		t.Fatalf("status after = %+v, %v", st, err)
	}
	receipt := onlyReceipt(t, journal)
	last, left, err := engine.LastApplied(journal, u.ID())
	if err != nil || last == nil || last.RunID != receipt.RunID || len(left) > 0 {
		t.Fatalf("the last apply = %+v, %q, %v, want run %s", last, left, err, receipt.RunID)
	}
	u.SetLast(last, left)
	// Without values the ones in place stay, and nothing is left to do.
	repeat, err := u.Plan(t.Context(), contract.Inputs{})
	if err != nil || len(repeat.BlockedBy) != 0 {
		t.Fatalf("repeat = %+v, %v", repeat, err)
	}
	for _, ch := range repeat.Changes {
		if ch.Action != contract.ActionNone {
			t.Errorf("the repeat wants to %s %s", ch.Action, ch.Target)
		}
	}
	if res, err := u.VerifyLast(t.Context(), repeat); err != nil || res.Outcome != contract.OutcomeVerified {
		t.Fatalf("verify against the journal = %+v, %v", res, err)
	}

	write(t, config, read(t, config)+"[pull]\n\trebase = true\n")
	if err := e.Apply(t.Context(), undoStep{u, receipt}, contract.Plan{Unit: u.ID()}); !errors.Is(err, ErrPlanDrifted) {
		t.Fatalf("the revert of an edited file = %v, want ErrPlanDrifted", err)
	}
	write(t, config, strings.TrimSuffix(read(t, config), "[pull]\n\trebase = true\n"))
	if err := e.Apply(t.Context(), undoStep{u, receipt}, contract.Plan{Unit: u.ID()}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, config); got != ownConfig {
		t.Errorf("%s = %q after the revert, want %q", config, got, ownConfig)
	}
	if got := read(t, identity); got != "(absent)" {
		t.Errorf("%s = %q after the revert, want no file", identity, got)
	}
}
