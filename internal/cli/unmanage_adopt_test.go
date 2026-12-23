package cli

import (
	"bytes"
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

type cliRootFixtureUnit struct {
	id   contract.UnitID
	path string
}

func (u *cliRootFixtureUnit) ID() contract.UnitID { return u.id }
func (u *cliRootFixtureUnit) Describe(_ context.Context) (contract.Description, error) {
	return contract.Description{
		Unit:       u.id,
		Scope:      contract.ScopeRoot,
		OwnedPaths: []string{u.path},
	}, nil
}
func (u *cliRootFixtureUnit) Plan(_ context.Context, _ contract.Inputs) (contract.Plan, error) {
	return contract.Plan{ID: contract.PlanID("p-" + string(u.id)), Unit: u.id, Digest: contract.Digest("d-" + string(u.id))}, nil
}
func (u *cliRootFixtureUnit) Apply(_ context.Context, _ contract.Tx, _ contract.Plan) error {
	return nil
}
func (u *cliRootFixtureUnit) Verify(_ context.Context, _ contract.Plan) (contract.Result, error) {
	return contract.Result{Unit: u.id, Outcome: contract.OutcomeVerified}, nil
}
func (u *cliRootFixtureUnit) Revert(_ context.Context, _ contract.Tx, _ contract.Receipt) error {
	return nil
}
func (u *cliRootFixtureUnit) Status(_ context.Context) (contract.Status, error) {
	return contract.Status{Unit: u.id}, nil
}

func TestUnmanageCLI(t *testing.T) {
	t.Parallel()
	eng, _, root, resolver := setupCLIEngineFixture(t)

	// Missing unit arg and bogus unit arg are usage errors (exit 2).
	if r := runCLIWithOpts(Options{}, "unmanage"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("unmanage without arg exit = %d, want 2", ExitCodeFor(r.err))
	}
	if r := runCLIWithOpts(Options{}, "unmanage", "not-a-unit"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("unmanage bogus unit exit = %d, want 2", ExitCodeFor(r.err))
	}

	var seenApprove string
	opts := Options{
		ResolveUnmanage: func(_ context.Context, sel UnmanageSelection) (*UnmanageTarget, error) {
			seenApprove = sel.ApprovePlan
			return &UnmanageTarget{Engine: eng, Resolver: resolver}, nil
		},
	}

	// Preview in JSON and plain modes does not write a tombstone.
	rPrev := runCLIWithOpts(opts, "unmanage", "shell", "--reason", "operator managed", "--json")
	if rPrev.err != nil {
		t.Fatalf("unmanage preview --json: err=%v stderr=%q", rPrev.err, rPrev.stderr)
	}
	var plan engine.UnmanagePlan
	if err := json.Unmarshal([]byte(rPrev.stdout), &plan); err != nil {
		t.Fatalf("decode unmanage preview JSON: %v\n%s", err, rPrev.stdout)
	}
	if plan.Unit != contract.UnitShell || plan.Reason != "operator managed" || len(plan.Receipts) != 1 {
		t.Fatalf("unexpected unmanage preview: %+v", plan)
	}

	rPlain := runCLIWithOpts(opts, "unmanage", "shell", "--plain")
	if rPlain.err != nil || !strings.Contains(rPlain.stdout, "Unmanage preview: shell") {
		t.Fatalf("unmanage preview --plain: err=%v stdout=%q", rPlain.err, rPlain.stdout)
	}

	// Apply unmanage records tombstone without modifying machine file.
	shellFile := filepath.Join(root, "etc", "wskit-cli", "shell.conf")
	beforeBytes, err := os.ReadFile(shellFile) //nolint:gosec // test temp root
	if err != nil {
		t.Fatal(err)
	}
	rApply := runCLIWithOpts(opts, "unmanage", "shell", "--apply", "--reason", "operator managed", "--approve-plan", "abcdef123456", "--json")
	if rApply.err != nil {
		t.Fatalf("unmanage --apply --json: err=%v stderr=%q", rApply.err, rApply.stderr)
	}
	if seenApprove != "abcdef123456" {
		t.Fatalf("UnmanageSelection.ApprovePlan = %q, want abcdef123456", seenApprove)
	}
	var res engine.UnmanageResult
	if err := json.Unmarshal([]byte(rApply.stdout), &res); err != nil {
		t.Fatalf("decode unmanage result JSON: %v", err)
	}
	if res.Tombstone.Unit != contract.UnitShell || len(res.Tombstone.PointRefs) != 1 {
		t.Fatalf("unexpected UnmanageResult: %+v", res)
	}
	afterBytes, err := os.ReadFile(shellFile) //nolint:gosec // test temp root
	if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("unmanage CLI modified machine file")
	}

	// Repeat unmanage is refused (exit 2).
	if rDup := runCLIWithOpts(opts, "unmanage", "shell", "--apply", "--json"); ExitCodeFor(rDup.err) != contract.ExitRefused {
		t.Fatalf("repeat unmanage exit = %d, want 2 (err=%v)", ExitCodeFor(rDup.err), rDup.err)
	}

	// Baseline unmanage is refused (exit 2).
	if rBase := runCLIWithOpts(opts, "unmanage", "baseline", "--apply", "--json"); ExitCodeFor(rBase.err) != contract.ExitRefused {
		t.Fatalf("baseline unmanage exit = %d, want 2 (err=%v)", ExitCodeFor(rBase.err), rBase.err)
	}

	// Direct read-only preview from --journal without ResolveUnmanage (canonical temp path).
	realBase, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	roJournal := filepath.Join(realBase, "journal")
	roLock := filepath.Join(realBase, "host.lock")
	roTarget := filepath.Join(realBase, "shell.conf")
	table := platformtest.NewProcessTable("boot-unm-ro")
	roEng, err := engine.New(engine.Options{
		JournalDir:  roJournal,
		HostLock:    roLock,
		Scope:       contract.ScopeUser,
		Containment: platformtest.NewContainment(table),
		Inspector:   table.Inspector(table.Spawn()),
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
	rRO := runCLIWithOpts(Options{}, "unmanage", "shell", "--journal", roJournal, "--json")
	if rRO.err != nil {
		t.Fatalf("unmanage --journal preview: err=%v stderr=%q", rRO.err, rRO.stderr)
	}
	var roPlan engine.UnmanagePlan
	if err := json.Unmarshal([]byte(rRO.stdout), &roPlan); err != nil {
		t.Fatalf("decode read-only unmanage preview: %v", err)
	}
	if roPlan.Unit != contract.UnitShell || len(roPlan.Receipts) != 1 {
		t.Fatalf("unexpected read-only unmanage plan: %+v", roPlan)
	}
}

func TestAdoptCLIUserRootAndFleetDraftAndStop(t *testing.T) {
	t.Parallel()
	eng, _, root, baseResolver := setupCLIEngineFixture(t)

	// Missing and bogus unit args are usage errors (exit 2).
	if r := runCLIWithOpts(Options{}, "adopt"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("adopt without arg exit = %d, want 2", ExitCodeFor(r.err))
	}
	if r := runCLIWithOpts(Options{}, "adopt", "not-a-unit"); ExitCodeFor(r.err) != contract.ExitRefused {
		t.Fatalf("adopt bogus unit exit = %d, want 2", ExitCodeFor(r.err))
	}

	uSSH := &cliRootFixtureUnit{id: contract.UnitSSH, path: "/etc/wskit-cli/sshd.conf"}
	if err := os.WriteFile(filepath.Join(root, "etc", "wskit-cli", "sshd.conf"), []byte("PermitRootLogin no\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolver := func(ctx context.Context, id contract.UnitID) (contract.Unit, contract.Plan, error) {
		if id == contract.UnitSSH {
			p, err := uSSH.Plan(ctx, contract.Inputs{})
			return uSSH, p, err
		}
		return baseResolver(ctx, id)
	}

	localCfg := filepath.Join(t.TempDir(), "local.toml")
	if err := os.WriteFile(localCfg, []byte("purpose = \"developer\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		ResolveAdopt: func(_ context.Context, sel AdoptSelection) (*AdoptTarget, error) {
			return &AdoptTarget{
				Engine:   eng,
				Resolver: resolver,
				Options: engine.AdoptOptions{
					ConfigPath:   sel.ConfigPath,
					FleetConfig:  sel.FleetConfig,
					ConfigValues: map[string]any{"adopted": true},
				},
			}, nil
		},
	}

	// Unmanage shell first so adopt transfers ownership back.
	if _, err := eng.Unmanage(context.Background(), contract.UnitShell, resolver, engine.UnmanageOptions{}); err != nil {
		t.Fatal(err)
	}

	// Preview adopt for user unit (plain and JSON).
	rPrev := runCLIWithOpts(opts, "adopt", "shell", "--config", localCfg, "--json")
	if rPrev.err != nil {
		t.Fatalf("adopt preview --json: err=%v stderr=%q", rPrev.err, rPrev.stderr)
	}
	var plan engine.AdoptPlan
	if err := json.Unmarshal([]byte(rPrev.stdout), &plan); err != nil {
		t.Fatalf("decode adopt preview JSON: %v", err)
	}
	if plan.DraftOnly || !plan.WasTombstoned {
		t.Fatalf("unexpected user adopt preview: %+v", plan)
	}

	// Local user-scope adopt --apply succeeds (exit 0) and updates local config.
	rApply := runCLIWithOpts(opts, "adopt", "shell", "--config", localCfg, "--apply", "--json")
	if rApply.err != nil {
		t.Fatalf("adopt --apply user unit: err=%v stderr=%q", rApply.err, rApply.stderr)
	}
	var res engine.AdoptResult
	if err := json.Unmarshal([]byte(rApply.stdout), &res); err != nil {
		t.Fatalf("decode adopt result JSON: %v", err)
	}
	if !res.Applied || res.Drafted || !res.ConfigUpdated {
		t.Fatalf("unexpected user AdoptResult: %+v", res)
	}

	// Root unit adopt --apply drafts and stops with exit 3 and single JSON document.
	rRoot := runCLIWithOpts(opts, "adopt", "ssh", "--config", localCfg, "--apply", "--json")
	if ExitCodeFor(rRoot.err) != contract.ExitPersonMustAct || !errors.Is(rRoot.err, engine.ErrAdoptDrafted) {
		t.Fatalf("root adopt exit = %d (err=%v), want exit 3 / ErrAdoptDrafted", ExitCodeFor(rRoot.err), rRoot.err)
	}
	if rRoot.stderr != "" {
		t.Fatalf("root adopt --json wrote unexpected stderr: %q", rRoot.stderr)
	}
	var rootRes engine.AdoptResult
	if err := json.Unmarshal([]byte(rRoot.stdout), &rootRes); err != nil {
		t.Fatalf("decode root adopt draft JSON: %v\n%s", err, rRoot.stdout)
	}
	if !rootRes.Drafted || rootRes.Applied || rootRes.Draft == nil {
		t.Fatalf("unexpected root draft AdoptResult: %+v", rootRes)
	}

	// Root unit adopt --apply in plain mode prints readable draft summary and exits 3.
	rRootPlain := runCLIWithOpts(opts, "adopt", "ssh", "--config", localCfg, "--apply", "--plain")
	if ExitCodeFor(rRootPlain.err) != contract.ExitPersonMustAct || !strings.Contains(rRootPlain.stdout, "Drafted adopt for ssh and stopped") {
		t.Fatalf("root adopt --plain = (err=%v, stdout=%q)", rRootPlain.err, rRootPlain.stdout)
	}

	// Fleet config via --fleet-config AND via kit.lock directory auto-detection
	// both draft and stop with exit 3 even for a user-scope unit!
	fleetDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fleetDir, "machines"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fleetDir, "kit.lock"), []byte("1.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fleetProfile := filepath.Join(fleetDir, "machines", "acme-ws-001.toml")
	origFleet := []byte("state = \"approved\"\n")
	if err := os.WriteFile(fleetProfile, origFleet, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "explicit --fleet-config", args: []string{"adopt", "shell", "--fleet-config", fleetProfile, "--apply", "--json"}},
		{name: "auto-detected kit.lock via --config", args: []string{"adopt", "shell", "--config", fleetProfile, "--apply", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCLIWithOpts(opts, tc.args...)
			if ExitCodeFor(r.err) != contract.ExitPersonMustAct || !errors.Is(r.err, engine.ErrAdoptDrafted) {
				t.Fatalf("%s exit = %d (err=%v), want exit 3 / ErrAdoptDrafted", tc.name, ExitCodeFor(r.err), r.err)
			}
			if r.stderr != "" {
				t.Fatalf("%s --json unexpected stderr: %q", tc.name, r.stderr)
			}
			var fres engine.AdoptResult
			if err := json.Unmarshal([]byte(r.stdout), &fres); err != nil {
				t.Fatalf("%s decode JSON: %v\n%s", tc.name, err, r.stdout)
			}
			if !fres.Drafted || fres.Applied || fres.Draft == nil || !fres.Draft.FleetConfig {
				t.Fatalf("%s unexpected AdoptResult: %+v", tc.name, fres)
			}
			gotFleet, err := os.ReadFile(fleetProfile) //nolint:gosec // test temp file
			if err != nil || !bytes.Equal(gotFleet, origFleet) {
				t.Fatalf("%s mutated fleet profile!", tc.name)
			}
		})
	}
}
