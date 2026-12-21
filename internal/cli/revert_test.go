package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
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

func setupCLIEngineFixture(t *testing.T) (*engine.Engine, string, string, engine.Resolver) {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	journal := filepath.Join(base, "journal")
	hostLock := filepath.Join(base, "host.lock")
	pubDir := filepath.Join(base, "public")
	if err := os.MkdirAll(filepath.Join(root, "etc", "wskit-cli"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(pubDir, 0o750); err != nil {
		t.Fatal(err)
	}
	table := platformtest.NewProcessTable("boot-cli")
	self := table.Spawn()
	cont := platformtest.NewContainment(table)
	now := time.Date(2026, 11, 21, 15, 0, 0, 0, time.UTC)
	eng, err := engine.New(engine.Options{
		JournalDir:      journal,
		HostLock:        hostLock,
		Root:            root,
		PublicExportDir: pubDir,
		Scope:           contract.ScopeUser,
		Containment:     cont,
		Inspector:       table.Inspector(self),
		Now:             func() time.Time { now = now.Add(time.Minute); return now },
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
	uShell := &cliFixtureUnit{id: contract.UnitShell, path: "/etc/wskit-cli/shell.conf"}
	uRT := &cliFixtureUnit{id: contract.UnitRuntimes, path: "/etc/wskit-cli/rt.conf", deps: []contract.UnitID{contract.UnitShell}}
	for _, u := range []*cliFixtureUnit{uShell, uRT} {
		p, _ := u.Plan(ctx, contract.Inputs{})
		if err := eng.Apply(ctx, u, p); err != nil {
			t.Fatalf("Apply %s: %v", u.id, err)
		}
	}
	if _, err := eng.RecordPoint(ctx, engine.PointSpec{
		ID:         "sp-agent-12345678",
		Stage:      contract.StageAgent,
		Stable:     true,
		KitVersion: testVersion,
	}); err != nil {
		t.Fatalf("RecordPoint: %v", err)
	}
	units := map[contract.UnitID]*cliFixtureUnit{uShell.id: uShell, uRT.id: uRT}
	resolver := func(ctx context.Context, id contract.UnitID) (contract.Unit, contract.Plan, error) {
		u := units[id]
		p, err := u.Plan(ctx, contract.Inputs{})
		return u, p, err
	}
	return eng, journal, root, resolver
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
	_, journal, _, _ := setupCLIEngineFixture(t)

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
}

func TestRevertAndResumeCLI(t *testing.T) {
	t.Parallel()
	eng, journal, root, resolver := setupCLIEngineFixture(t)

	// Missing --to is a usage error (exit 2).
	rMissing := runCLIWithOpts(Options{}, "revert")
	if ExitCodeFor(rMissing.err) != contract.ExitRefused {
		t.Fatalf("revert without --to exit = %d, want 2", ExitCodeFor(rMissing.err))
	}

	// Preview via ResolveRevert (with Engine Root) in JSON and plain modes.
	opts := Options{
		ResolveRevert: func(_ context.Context, _ RevertSelection) (*RevertTarget, error) {
			return &RevertTarget{Engine: eng, Resolver: resolver}, nil
		},
		ResolveResume: func(_ context.Context, _ ResumeSelection) (*ResumeTarget, error) {
			return &ResumeTarget{Engine: eng, Resolver: resolver}, nil
		},
	}

	rPrev := runCLIWithOpts(opts, "revert", "--to", "baseline", "--json")
	if rPrev.err != nil {
		t.Fatalf("revert preview --json: err=%v stderr=%q", rPrev.err, rPrev.stderr)
	}
	var plan engine.RevertPlan
	if err := json.Unmarshal([]byte(rPrev.stdout), &plan); err != nil {
		t.Fatalf("decode revert preview JSON: %v", err)
	}
	if plan.Target != engine.PointBaseline || len(plan.Steps) != 2 {
		t.Fatalf("revert preview plan = %+v, want target=baseline and 2 steps", plan)
	}
	if plan.Steps[0].Unit != contract.UnitRuntimes || plan.Steps[1].Unit != contract.UnitShell {
		t.Fatalf("revert preview order = %+v, want [runtimes, shell]", plan.Steps)
	}

	rPrevPlain := runCLIWithOpts(opts, "revert", "--to", "baseline", "--plain")
	if rPrevPlain.err != nil || !strings.Contains(rPrevPlain.stdout, "Revert preview -> baseline") {
		t.Fatalf("revert preview --plain: err=%v stdout=%q", rPrevPlain.err, rPrevPlain.stdout)
	}
	_ = journal

	// Drift stops revert --apply with exit 6 (ClassDrift).
	if err := os.WriteFile(filepath.Join(root, "etc", "wskit-cli", "shell.conf"), []byte("drifted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rDrift := runCLIWithOpts(opts, "revert", "--to", "baseline", "--apply", "--json")
	if ExitCodeFor(rDrift.err) != contract.ExitDriftFound {
		t.Fatalf("revert with drift exit = %d, want 6 (err=%v stdout=%q)", ExitCodeFor(rDrift.err), rDrift.err, rDrift.stdout)
	}

	// --drift overwrite proceeds and reverts both units to baseline.
	rApply := runCLIWithOpts(opts, "revert", "--to", "baseline", "--apply", "--drift", "overwrite", "--json")
	if rApply.err != nil {
		t.Fatalf("revert --apply --drift overwrite: err=%v stderr=%q", rApply.err, rApply.stderr)
	}
	var res engine.RevertResult
	if err := json.Unmarshal([]byte(rApply.stdout), &res); err != nil {
		t.Fatalf("decode revert result JSON: %v", err)
	}
	if res.Target != engine.PointBaseline || len(res.StepsUndone) != 2 {
		t.Fatalf("RevertResult = %+v, want baseline with 2 steps undone", res)
	}

	// Resume on idle journal returns ResumeNothing cleanly.
	rRes := runCLIWithOpts(opts, "resume", "--json")
	if rRes.err != nil {
		t.Fatalf("resume idle: err=%v stderr=%q", rRes.err, rRes.stderr)
	}
	var resOut engine.ResumeResult
	if err := json.Unmarshal([]byte(rRes.stdout), &resOut); err != nil {
		t.Fatalf("decode resume JSON: %v", err)
	}
	if resOut.Action != engine.ResumeNothing {
		t.Fatalf("resume idle action = %s, want nothing", resOut.Action)
	}

	// Read-only preview directly from --journal with real canonical temp paths (ResolveRevert == nil).
	realBase, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roJournal := filepath.Join(realBase, "journal")
	roLock := filepath.Join(realBase, "host.lock")
	roTarget := filepath.Join(realBase, "target.conf")
	table := platformtest.NewProcessTable("boot-ro")
	self := table.Spawn()
	roEng, err := engine.New(engine.Options{
		JournalDir:  roJournal,
		HostLock:    roLock,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(table),
		Inspector:   table.Inspector(self),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roEng.RecordBaselinePoint(context.Background(), engine.BaselinePointSpec{
		Record:     &contract.BaselineRecord{Label: contract.BaselineLabelPreKit, Scope: contract.ScopeUser},
		KitVersion: testVersion,
	}); err != nil {
		t.Fatal(err)
	}
	uLeaf := &cliFixtureUnit{id: contract.UnitShell, path: roTarget}
	pLeaf, _ := uLeaf.Plan(context.Background(), contract.Inputs{})
	if err := roEng.Apply(context.Background(), uLeaf, pLeaf); err != nil {
		t.Fatal(err)
	}
	rJournalPrev := runCLIWithOpts(Options{}, "revert", "--to", "baseline", "--journal", roJournal, "--json")
	if rJournalPrev.err != nil {
		t.Fatalf("revert preview --journal: err=%v stderr=%q", rJournalPrev.err, rJournalPrev.stderr)
	}
	var jPlan engine.RevertPlan
	if err := json.Unmarshal([]byte(rJournalPrev.stdout), &jPlan); err != nil {
		t.Fatalf("decode journal revert preview JSON: %v", err)
	}
	if jPlan.Target != engine.PointBaseline || len(jPlan.Steps) != 1 || jPlan.Steps[0].Unit != contract.UnitShell {
		t.Fatalf("journal revert preview = %+v, want 1 shell step", jPlan)
	}
	if len(jPlan.Digest) != 64 {
		t.Fatalf("journal revert preview digest = %q, want 64-char sha256 hex", jPlan.Digest)
	}
}

func TestRevertCLIApprovePlanFlagForwarded(t *testing.T) {
	t.Parallel()
	eng, _, _, resolver := setupCLIEngineFixture(t)

	var seenApprove string
	cliOpts := Options{
		ResolveRevert: func(_ context.Context, sel RevertSelection) (*RevertTarget, error) {
			seenApprove = sel.ApprovePlan
			return &RevertTarget{Engine: eng, Resolver: resolver}, nil
		},
	}

	rPrev := runCLIWithOpts(cliOpts, "revert", "--to", "baseline", "--json")
	if rPrev.err != nil {
		t.Fatalf("revert preview: err=%v stderr=%q", rPrev.err, rPrev.stderr)
	}
	var plan engine.RevertPlan
	if err := json.Unmarshal([]byte(rPrev.stdout), &plan); err != nil {
		t.Fatalf("decode revert preview: %v", err)
	}
	phrase := engine.ApprovalPhrase(plan.Digest)
	if len(phrase) != 12 {
		t.Fatalf("expected 12-char approval phrase, got %q (digest=%q)", phrase, plan.Digest)
	}

	rApply := runCLIWithOpts(cliOpts, "revert", "--to", "baseline", "--apply", "--approve-plan", phrase, "--json")
	if rApply.err != nil {
		t.Fatalf("revert --apply --approve-plan: err=%v stderr=%q", rApply.err, rApply.stderr)
	}
	if seenApprove != phrase {
		t.Fatalf("RevertSelection.ApprovePlan = %q, want %q", seenApprove, phrase)
	}
}
