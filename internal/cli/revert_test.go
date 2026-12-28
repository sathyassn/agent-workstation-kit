package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sathyassn/agent-workstation-kit/internal/contract"
	"github.com/sathyassn/agent-workstation-kit/internal/engine"
	"github.com/sathyassn/agent-workstation-kit/internal/platform/platformtest"
)

type cliFixtureUnit struct {
	id   contract.UnitID
	path string
	deps []contract.UnitID
}

func (u *cliFixtureUnit) ID() contract.UnitID { return u.id }
func (u *cliFixtureUnit) Describe(_ context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       u.id,
		Scope:      contract.ScopeUser,
		DependsOn:  u.deps,
		OwnedPaths: []string{u.path},
	}, nil
}
func (u *cliFixtureUnit) Plan(_ context.Context, _ contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: contract.PlanID("p-" + string(u.id)), Unit: u.id, Digest: contract.Digest("d-" + string(u.id))}, nil
}
func (u *cliFixtureUnit) Apply(ctx context.Context, tx contract.Tx, _ contract.Plan) error {
	return tx.WriteFile(ctx, u.path, []byte("applied-"+string(u.id)+"\n"), 0o600, contract.Owner{UID: os.Getuid(), GID: os.Getgid()})
}
func (u *cliFixtureUnit) Verify(_ context.Context, _ contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: u.id, Outcome: contract.OutcomeVerified}, nil
}
func (u *cliFixtureUnit) Revert(_ context.Context, _ contract.Tx, _ contract.Receipt) error {
	return nil
}
func (u *cliFixtureUnit) Status(_ context.Context) (contract.Status, error) {
	return contract.Status{Unit: u.id}, nil
}

// journalWithPoints is a journal that holds a baseline and a stable point.
// Only tests can write the second one in this version.
func journalWithPoints(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	journal := filepath.Join(base, "journal")
	table := platformtest.NewProcessTable("boot-cli")
	now := time.Date(2026, 11, 21, 15, 0, 0, 0, time.UTC)
	if err := os.MkdirAll(filepath.Join(base, "root", "etc", "wskit-cli"), 0o750); err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Options{
		JournalDir:  journal,
		HostLock:    filepath.Join(base, "host.lock"),
		Root:        filepath.Join(base, "root"),
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(table),
		Inspector:   table.Inspector(table.Spawn()),
		Now:         func() time.Time { now = now.Add(time.Minute); return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.RecordBaselinePoint(ctx, engine.BaselinePointSpec{
		Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser},
		KitVersion: testVersion,
	}); err != nil {
		t.Fatalf("RecordBaselinePoint: %v", err)
	}
	u := &cliFixtureUnit{id: contract.UnitShell, path: "/etc/wskit-cli/shell.conf"}
	p, _ := u.Plan(ctx, contract.Inputs{})
	if err := eng.Apply(ctx, u, p); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if _, err := eng.RecordPoint(ctx, engine.PointSpec{
		ID: "sp-agent-12345678", Stage: contract.StageAgent, Stable: true, KitVersion: testVersion,
	}); err != nil {
		t.Fatalf("RecordPoint: %v", err)
	}
	return journal
}

func runCLIWithOpts(opts Options, args ...string) result {
	var out, errOut bytes.Buffer
	opts.Stdin = strings.NewReader("")
	opts.Stdout = &out
	opts.Stderr = &errOut
	if opts.Getenv == nil {
		opts.Getenv = func(string) string { return "" }
	}
	opts.Version = testVersion
	err := Execute(context.Background(), args, opts)
	return result{err: err, stdout: out.String(), stderr: errOut.String()}
}

func TestRestorePointsCLI(t *testing.T) {
	t.Parallel()
	journal := journalWithPoints(t)

	// Plain output lists both baseline and stable point.
	r := runCLIWithOpts(Options{}, "restore-points", "--journal", journal)
	if r.err != nil {
		t.Fatalf("restore-points plain: err=%v stderr=%q", r.err, r.stderr)
	}
	if !strings.Contains(r.stdout, "baseline") || !strings.Contains(r.stdout, "sp-agent-12345678") {
		t.Fatalf("restore-points plain output unexpected:\n%s", r.stdout)
	}

	// JSON output decodes into RestorePointsExport with stable alias set.
	rj := runCLIWithOpts(Options{}, "restore-points", "--journal", journal, "--json")
	if rj.err != nil {
		t.Fatalf("restore-points --json: err=%v stderr=%q", rj.err, rj.stderr)
	}
	var exp engine.RestorePointsExport
	if err := json.Unmarshal([]byte(rj.stdout), &exp); err != nil {
		t.Fatalf("decode restore-points JSON: %v\n%s", err, rj.stdout)
	}
	if exp.Stable != "sp-agent-12345678" || len(exp.Points) != 2 {
		t.Fatalf("RestorePointsExport = %+v, want stable=sp-agent-12345678 and 2 points", exp)
	}

	// Read-only refusal for --apply.
	ra := runCLIWithOpts(Options{}, "restore-points", "--journal", journal, "--apply")
	if ExitCodeFor(ra.err) != contract.ExitRefused {
		t.Fatalf("restore-points --apply exit = %d, want 2 (err=%v)", ExitCodeFor(ra.err), ra.err)
	}

	// Empty journal reports cleanly.
	re := runCLIWithOpts(Options{}, "restore-points", "--journal", t.TempDir())
	if re.err != nil || !strings.Contains(re.stdout, "No restore points") {
		t.Fatalf("empty restore-points = (err=%v, stdout=%q)", re.err, re.stdout)
	}

	// Without HOME and without an answer of the system, XDG_STATE_HOME alone does
	// not name the folder.
	rx := runCLIWithOpts(Options{
		Getenv: func(k string) string {
			if k == xdgStateHomeEnv {
				return filepath.Dir(filepath.Dir(journal))
			}
			return ""
		},
		AgentPlacement: &AgentPlacementHooks{LookupUID: func(string) (*user.User, error) { return nil, user.UnknownUserIdError(0) }},
	}, "restore-points")
	if rx.err == nil || !strings.Contains(rx.err.Error(), "the state folder of this account cannot be found") {
		t.Fatalf("restore-points without HOME and account = (err=%v, stdout=%q)", rx.err, rx.stdout)
	}
}

// The account home is looked up once: a second lookup that fails must not let
// XDG_STATE_HOME name the folder after the first one gave the home.
func TestDefaultJournalDirLooksUpTheHomeOnce(t *testing.T) {
	t.Parallel()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	lookups := 0
	opts := Options{
		Getenv: func(k string) string {
			if k == xdgStateHomeEnv {
				return elsewhere
			}
			return ""
		},
		AgentPlacement: &AgentPlacementHooks{LookupUID: func(id string) (*user.User, error) {
			lookups++
			if lookups > 1 {
				return nil, user.UnknownUserIdError(0)
			}
			return &user.User{Uid: id, HomeDir: home}, nil
		}},
	}
	got, err := defaultJournalDir(opts)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".local", "state", kitFolderName, defaultJournal)
	if got != want || lookups != 1 {
		t.Fatalf("defaultJournalDir = %q after %d lookups, want %q after one", got, lookups, want)
	}
}
